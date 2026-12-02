package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/dmakeienko/tabularium/internal/classify"
	"github.com/dmakeienko/tabularium/internal/source"
)

// MissesToRemove is the number of consecutive successful reads without an
// endpoint after which it counts as removed.
const MissesToRemove = 2

// Coverage tells which zones were really read in this cycle.
type Coverage struct {
	Read     map[string]bool // zones read in full in this cycle
	Listed   map[string]bool // zones present in the source's zone listing
	Complete bool            // the listing is trustworthy
}

// Covers reports whether the absence of an endpoint of zone is meaningful.
// The zero Coverage covers nothing.
func (c Coverage) Covers(zone string) bool {
	if c.Read[zone] {
		return true
	}
	return c.Complete && c.Listed != nil && !c.Listed[zone]
}

// SyncInput is everything Reconcile needs for one source.
type SyncInput struct {
	Source     string
	Static     bool // the static source: entries vanish from the DB when they vanish from config
	Candidates []classify.Candidate
	Coverage   Coverage
	Tombstones []source.Tombstone
	Now        time.Time
	NewWindow  time.Duration
}

// Stats counts what a Reconcile did.
type Stats struct {
	Added, Removed, Relabelled, Unchanged int
}

type row struct {
	Endpoint
	misses int
}

// Reconcile updates the stored endpoints of one source from fresh candidates
// and writes the change log, all in one transaction.
func (s *Store) Reconcile(ctx context.Context, in SyncInput) (Stats, error) {
	var st Stats
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := loadSource(ctx, tx, in.Source)
	if err != nil {
		return st, err
	}
	imported, err := importedZones(ctx, tx, in.Source)
	if err != nil {
		return st, err
	}
	now := in.Now.UTC()
	seen := make(map[string]bool, len(in.Candidates))

	for _, c := range in.Candidates {
		seen[c.Key] = true
		old, found := existing[c.Key]
		switch {
		case !found:
			initial := in.Static || !imported[c.Zone]
			id, err := insert(ctx, tx, in.Source, c, now, initial)
			if err != nil {
				return st, err
			}
			// A first import only logs endpoints that are really recent.
			logAt, log := now, !initial
			if initial && !c.Created.IsZero() && now.Sub(c.Created) <= in.NewWindow {
				logAt, log = c.Created.UTC(), true
			}
			if log {
				if err := addChange(ctx, tx, logAt, ChangeAdded, id, in.Source, c, ""); err != nil {
					return st, err
				}
				st.Added++
			}
		case !old.RemovedAt.IsZero():
			if err := update(ctx, tx, old.ID, c, now, true); err != nil {
				return st, err
			}
			if err := addChange(ctx, tx, now, ChangeAdded, old.ID, in.Source, c, "returned"); err != nil {
				return st, err
			}
			st.Added++
		default:
			diff := diffFields(old.Endpoint, c)
			if err := update(ctx, tx, old.ID, c, now, false); err != nil {
				return st, err
			}
			if len(diff) > 0 {
				b, _ := json.Marshal(diff)
				if err := addChange(ctx, tx, now, ChangeRelabelled, old.ID, in.Source, c, string(b)); err != nil {
					return st, err
				}
				st.Relabelled++
			} else {
				st.Unchanged++
			}
		}
	}

	tombs := map[string]source.Tombstone{}
	for _, t := range in.Tombstones {
		tombs[t.Name] = t
	}
	for key, old := range existing {
		if seen[key] {
			continue
		}
		if in.Static {
			if _, err := tx.ExecContext(ctx, `DELETE FROM endpoints WHERE id = ?`, old.ID); err != nil {
				return st, err
			}
			continue
		}
		if !old.RemovedAt.IsZero() {
			continue
		}
		var removedAt time.Time
		if t, ok := tombs[old.Host]; ok && in.Coverage.Covers(old.Zone) {
			removedAt = t.At.UTC()
			if removedAt.After(now) {
				removedAt = now
			}
		} else if in.Coverage.Covers(old.Zone) {
			if old.misses+1 < MissesToRemove {
				if _, err := tx.ExecContext(ctx, `UPDATE endpoints SET miss_count = miss_count + 1 WHERE id = ?`, old.ID); err != nil {
					return st, err
				}
				continue
			}
			removedAt = now
		} else {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE endpoints SET removed_at = ?, miss_count = miss_count + 1 WHERE id = ?`, removedAt.Unix(), old.ID); err != nil {
			return st, err
		}
		gone := classify.Candidate{Source: in.Source, URL: old.URL, Host: old.Host, Service: old.Service, Cluster: old.Cluster}
		if err := addChange(ctx, tx, removedAt, ChangeRemoved, old.ID, in.Source, gone, ""); err != nil {
			return st, err
		}
		st.Removed++
	}

	for zone := range in.Coverage.Read {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO zone_state (source, zone, imported_at) VALUES (?, ?, ?)`, in.Source, zone, now.Unix()); err != nil {
			return st, err
		}
	}
	return st, tx.Commit()
}

func loadSource(ctx context.Context, tx *sql.Tx, src string) (map[string]row, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+endpointCols+`, miss_count FROM endpoints WHERE source = ?`, src)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]row{}
	for rows.Next() {
		var r row
		var labels, refs string
		var first, last int64
		var created, removed sql.NullInt64
		var initial int
		e := &r.Endpoint
		if err := rows.Scan(&e.ID, &e.Source, &e.Key, &e.Zone, &e.Host, &e.URL, &e.Service, &e.Cluster, &e.ClusterRaw,
			&e.HostedOn, &e.Unassigned, &e.Rule, &labels, &refs, &first, &last, &created, &removed, &initial, &r.misses); err != nil {
			return nil, err
		}
		if removed.Valid {
			e.RemovedAt = time.Unix(removed.Int64, 0).UTC()
		}
		if err := json.Unmarshal([]byte(labels), &e.Labels); err != nil {
			return nil, fmt.Errorf("endpoint %d labels: %w", e.ID, err)
		}
		out[e.Key] = r
	}
	return out, rows.Err()
}

func importedZones(ctx context.Context, tx *sql.Tx, src string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT zone FROM zone_state WHERE source = ?`, src)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var z string
		if err := rows.Scan(&z); err != nil {
			return nil, err
		}
		out[z] = true
	}
	return out, rows.Err()
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.Unix()
}

func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

func insert(ctx context.Context, tx *sql.Tx, src string, c classify.Candidate, now time.Time, initial bool) (int64, error) {
	init := 0
	if initial {
		init = 1
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO endpoints
		(source, key, zone, host, url, service, cluster, cluster_raw, hosted_on, unassigned, rule, labels, refs,
		 first_seen, last_seen, source_created, initial)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		src, c.Key, c.Zone, c.Host, c.URL, c.Service, c.Cluster, c.ClusterRaw, c.HostedOn, c.Unassigned, c.Rule,
		marshal(orEmpty(c.Labels)), marshal(orEmptyRefs(c.Refs)), now.Unix(), now.Unix(), nullTime(c.Created), init)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func update(ctx context.Context, tx *sql.Tx, id int64, c classify.Candidate, now time.Time, revive bool) error {
	q := `UPDATE endpoints SET zone=?, host=?, url=?, service=?, cluster=?, cluster_raw=?, hosted_on=?, unassigned=?, rule=?,
		labels=?, refs=?, last_seen=?, miss_count=0,
		source_created=COALESCE(?, source_created)`
	if revive {
		q += `, removed_at=NULL`
	}
	_, err := tx.ExecContext(ctx, q+` WHERE id=?`,
		c.Zone, c.Host, c.URL, c.Service, c.Cluster, c.ClusterRaw, c.HostedOn, c.Unassigned, c.Rule,
		marshal(orEmpty(c.Labels)), marshal(orEmptyRefs(c.Refs)), now.Unix(), nullTime(c.Created), id)
	return err
}

func orEmpty(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func orEmptyRefs(r []classify.Ref) []classify.Ref {
	if r == nil {
		return []classify.Ref{}
	}
	return r
}

func addChange(ctx context.Context, tx *sql.Tx, at time.Time, kind string, id int64, src string, c classify.Candidate, detail string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO changes (at, kind, endpoint_id, source, url, host, service, cluster, detail)
		VALUES (?,?,?,?,?,?,?,?,?)`, at.Unix(), kind, id, src, c.URL, c.Host, c.Service, c.Cluster, detail)
	return err
}

// diffFields lists the fields that differ between the stored endpoint and a
// fresh candidate, as field -> [old, new].
func diffFields(old Endpoint, c classify.Candidate) map[string][2]string {
	d := map[string][2]string{}
	cmp := func(name, a, b string) {
		if a != b {
			d[name] = [2]string{a, b}
		}
	}
	cmp("service", old.Service, c.Service)
	cmp("cluster", old.Cluster, c.Cluster)
	cmp("cluster_raw", old.ClusterRaw, c.ClusterRaw)
	cmp("hosted_on", old.HostedOn, c.HostedOn)
	cmp("unassigned", old.Unassigned, c.Unassigned)
	cmp("url", old.URL, c.URL)
	if !maps.Equal(orEmpty(old.Labels), orEmpty(c.Labels)) {
		d["labels"] = [2]string{marshal(orEmpty(old.Labels)), marshal(orEmpty(c.Labels))}
	}
	return d
}

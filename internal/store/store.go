// Package store keeps endpoints and their change log in SQLite.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// migrations run in order; the number of applied ones is kept in user_version.
var migrations = []string{
	`CREATE TABLE endpoints (
		id               INTEGER PRIMARY KEY AUTOINCREMENT,
		source           TEXT NOT NULL,
		key              TEXT NOT NULL,
		zone             TEXT NOT NULL DEFAULT '',
		host             TEXT NOT NULL,
		url              TEXT NOT NULL,
		service          TEXT NOT NULL DEFAULT '',
		cluster          TEXT NOT NULL DEFAULT '',
		cluster_raw      TEXT NOT NULL DEFAULT '',
		hosted_on        TEXT NOT NULL DEFAULT '',
		unassigned       TEXT NOT NULL DEFAULT '',
		rule             TEXT NOT NULL DEFAULT '',
		labels           TEXT NOT NULL DEFAULT '{}',
		refs             TEXT NOT NULL DEFAULT '[]',
		first_seen       INTEGER NOT NULL,
		last_seen        INTEGER NOT NULL,
		source_created   INTEGER,
		removed_at       INTEGER,
		miss_count       INTEGER NOT NULL DEFAULT 0,
		initial          INTEGER NOT NULL DEFAULT 0,
		UNIQUE (source, key)
	);
	CREATE INDEX endpoints_removed ON endpoints (removed_at);
	CREATE TABLE changes (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		at          INTEGER NOT NULL,
		kind        TEXT NOT NULL,
		endpoint_id INTEGER NOT NULL,
		source      TEXT NOT NULL,
		url         TEXT NOT NULL,
		host        TEXT NOT NULL,
		service     TEXT NOT NULL DEFAULT '',
		cluster     TEXT NOT NULL DEFAULT '',
		detail      TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX changes_at ON changes (at);
	CREATE TABLE zone_state (
		source      TEXT NOT NULL,
		zone        TEXT NOT NULL,
		imported_at INTEGER NOT NULL,
		PRIMARY KEY (source, zone)
	);`,
}

// Store is a SQLite-backed store. There must be a single writer process.
type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// Reconcile runs one transaction at a time; a few readers are fine.
	db.SetMaxOpenConns(4)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this binary supports (%d)", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// Endpoint is one stored endpoint.
type Endpoint struct {
	ID            int64
	Source        string
	Key           string
	Zone          string
	Host          string
	URL           string
	Service       string
	Cluster       string
	ClusterRaw    string
	HostedOn      string
	Unassigned    string
	Rule          string
	Labels        map[string]string
	Refs          []Ref
	FirstSeen     time.Time
	LastSeen      time.Time
	SourceCreated time.Time // zero when the source has no creation time
	RemovedAt     time.Time // zero while the endpoint exists
	Initial       bool      // found during the first import of its zone
}

// Ref is a reference to a source record.
type Ref struct {
	Type   string   `json:"type"`
	Values []string `json:"values"`
}

// Change kinds.
const (
	ChangeAdded      = "added"
	ChangeRemoved    = "removed"
	ChangeRelabelled = "relabelled"
)

// Change is one entry of the change log.
type Change struct {
	ID         int64
	At         time.Time
	Kind       string
	EndpointID int64
	Source     string
	URL        string
	Host       string
	Service    string
	Cluster    string
	Detail     string
}

const endpointCols = `id, source, key, zone, host, url, service, cluster, cluster_raw, hosted_on, unassigned, rule,
	labels, refs, first_seen, last_seen, source_created, removed_at, initial`

type scanner interface{ Scan(dest ...any) error }

func scanEndpoint(r scanner) (Endpoint, error) {
	var (
		e                Endpoint
		labels, refs     string
		first, last      int64
		created, removed sql.NullInt64
		initial          int
	)
	if err := r.Scan(&e.ID, &e.Source, &e.Key, &e.Zone, &e.Host, &e.URL, &e.Service, &e.Cluster, &e.ClusterRaw,
		&e.HostedOn, &e.Unassigned, &e.Rule, &labels, &refs, &first, &last, &created, &removed, &initial); err != nil {
		return e, err
	}
	e.FirstSeen, e.LastSeen = time.Unix(first, 0).UTC(), time.Unix(last, 0).UTC()
	if created.Valid {
		e.SourceCreated = time.Unix(created.Int64, 0).UTC()
	}
	if removed.Valid {
		e.RemovedAt = time.Unix(removed.Int64, 0).UTC()
	}
	e.Initial = initial != 0
	if err := json.Unmarshal([]byte(labels), &e.Labels); err != nil {
		return e, fmt.Errorf("endpoint %d labels: %w", e.ID, err)
	}
	if err := json.Unmarshal([]byte(refs), &e.Refs); err != nil {
		return e, fmt.Errorf("endpoint %d refs: %w", e.ID, err)
	}
	return e, nil
}

// Endpoints returns every stored endpoint, removed ones included.
func (s *Store) Endpoints(ctx context.Context) ([]Endpoint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+endpointCols+` FROM endpoints ORDER BY host, source, key`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Endpoint
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Changes returns the change log entries at or after since, newest first.
func (s *Store) Changes(ctx context.Context, since time.Time) ([]Change, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, at, kind, endpoint_id, source, url, host, service, cluster, detail
		 FROM changes WHERE at >= ? ORDER BY at DESC, id DESC`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Change
	for rows.Next() {
		var c Change
		var at int64
		if err := rows.Scan(&c.ID, &at, &c.Kind, &c.EndpointID, &c.Source, &c.URL, &c.Host, &c.Service, &c.Cluster, &c.Detail); err != nil {
			return nil, err
		}
		c.At = time.Unix(at, 0).UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

// Purge deletes change log entries and removed endpoints older than before.
func (s *Store) Purge(ctx context.Context, before time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM changes WHERE at < ?`, before.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM endpoints WHERE removed_at IS NOT NULL AND removed_at < ?`, before.Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteSourcesNotIn removes the endpoints and import state of every source
// that is not in keep, for example after a source was removed from the config.
// The change log is kept.
func (s *Store) DeleteSourcesNotIn(ctx context.Context, keep []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	known := map[string]bool{}
	for _, k := range keep {
		known[k] = true
	}
	for _, q := range []struct{ list, del string }{
		{`SELECT DISTINCT source FROM endpoints`, `DELETE FROM endpoints WHERE source = ?`},
		{`SELECT DISTINCT source FROM zone_state`, `DELETE FROM zone_state WHERE source = ?`},
	} {
		rows, err := tx.QueryContext(ctx, q.list)
		if err != nil {
			return err
		}
		var gone []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				_ = rows.Close()
				return err
			}
			if !known[name] {
				gone = append(gone, name)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, name := range gone {
			if _, err := tx.ExecContext(ctx, q.del, name); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

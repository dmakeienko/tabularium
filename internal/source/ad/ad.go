package ad

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/source"
)

// Source reads AD-integrated DNS zones.
type Source struct {
	name       string
	urls       []string
	include    []string
	exclude    []string
	partitions []string
	dial       Dialer
}

// New builds a Source that talks to real domain controllers over LDAPS.
func New(cfg config.Source) (*Source, error) {
	l := cfg.LDAP
	if l == nil {
		return nil, errors.New("ldap settings are required")
	}
	pw := func() (string, error) {
		if l.PasswordFile != "" {
			b, err := os.ReadFile(l.PasswordFile)
			if err != nil {
				return "", err
			}
			return strings.TrimRight(string(b), "\r\n"), nil
		}
		v, ok := os.LookupEnv(l.PasswordEnv)
		if !ok || v == "" {
			return "", fmt.Errorf("environment variable %s is not set", l.PasswordEnv)
		}
		return v, nil
	}
	dial := NewDialer(DialOptions{
		BindDN: l.BindDN, Password: pw, CAFile: l.CAFile, ServerName: l.ServerName,
		Timeout: l.Timeout.D(), PageSize: l.PageSize,
	})
	return NewWithDialer(cfg, dial), nil
}

// NewWithDialer builds a Source on top of any Dialer (used by tests).
func NewWithDialer(cfg config.Source, dial Dialer) *Source {
	parts := cfg.Partitions
	if len(parts) == 0 {
		parts = []string{"domain", "forest"}
	}
	s := &Source{name: cfg.Name, include: cfg.ZonesInclude, exclude: cfg.ZonesExclude, partitions: parts, dial: dial}
	if cfg.LDAP != nil {
		s.urls = cfg.LDAP.URLs
	}
	return s
}

// Name implements source.Source.
func (s *Source) Name() string { return s.name }

// Kind implements source.Source.
func (s *Source) Kind() string { return config.KindActiveDirectory }

type zoneRef struct {
	name string // normalised
	dn   string
}

// Read implements source.Source. Each domain controller is tried in order;
// zones that fail on one are retried on the next.
func (s *Source) Read(ctx context.Context) (source.Result, error) {
	var (
		zones    []zoneRef
		complete bool
		have     bool
		done     = map[string]source.Zone{}
		zoneErr  = map[string]error{}
		lastErr  error
	)
	for _, u := range s.urls {
		if ctx.Err() != nil {
			return source.Result{}, ctx.Err()
		}
		conn, err := s.dial(ctx, u)
		if err != nil {
			lastErr = err
			continue
		}
		if !have {
			zones, complete, err = s.discover(conn)
			if err != nil {
				conn.Close()
				lastErr = fmt.Errorf("discover zones on %s: %w", u, err)
				continue
			}
			have = true
		}
		for _, z := range zones {
			if _, ok := done[z.name]; ok {
				continue
			}
			res, err := readZone(conn, z)
			if err != nil {
				zoneErr[z.name] = fmt.Errorf("read zone %s on %s: %w", z.name, u, err)
				continue
			}
			done[z.name] = res
			delete(zoneErr, z.name)
		}
		conn.Close()
		if len(done) == len(zones) {
			break
		}
	}
	if !have {
		if lastErr == nil {
			lastErr = errors.New("no domain controller configured")
		}
		return source.Result{}, lastErr
	}
	out := source.Result{Complete: complete}
	for _, z := range zones {
		if r, ok := done[z.name]; ok {
			out.Zones = append(out.Zones, r)
			continue
		}
		out.Zones = append(out.Zones, source.Zone{Name: z.name, Err: zoneErr[z.name]})
	}
	return out, nil
}

// discover lists the zones of the configured partitions. Complete is false
// when some partition could not be listed.
func (s *Source) discover(c Conn) (zones []zoneRef, complete bool, err error) {
	roots, err := c.Search("", ScopeBase, "(objectClass=*)",
		[]string{"namingContexts", "defaultNamingContext", "rootDomainNamingContext"})
	if err != nil {
		return nil, false, fmt.Errorf("read RootDSE: %w", err)
	}
	if len(roots) == 0 {
		return nil, false, errors.New("read RootDSE: empty answer")
	}
	bases, missing := s.partitionBases(roots[0])
	complete = len(missing) == 0
	seen := map[string]bool{}
	listed := 0
	var lastErr error
	for _, base := range bases {
		ents, err := c.Search(base, ScopeOneLevel, "(objectClass=dnsZone)", []string{"dc"})
		if err != nil {
			complete = false
			lastErr = fmt.Errorf("list zones in %s: %w", base, err)
			continue
		}
		listed++
		for _, e := range ents {
			name := normalizeZone(e.First("dc"))
			if name == "" || strings.HasPrefix(name, "..") || name == "rootdnsservers" || seen[name] || !s.zoneWanted(name) {
				continue
			}
			seen[name] = true
			zones = append(zones, zoneRef{name: name, dn: e.DN})
		}
	}
	if listed == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("none of the partitions %v exists on this server", s.partitions)
		}
		return nil, false, lastErr
	}
	sort.Slice(zones, func(i, j int) bool { return zones[i].name < zones[j].name })
	return zones, complete, nil
}

// partitionBases returns the CN=MicrosoftDNS containers of the wanted
// partitions, and the partitions that were not found on the server.
func (s *Source) partitionBases(root Entry) (bases, missing []string) {
	contexts := root.Strings("namingContexts")
	def := root.First("defaultNamingContext")
	find := func(prefix string) string {
		for _, nc := range contexts {
			if strings.HasPrefix(strings.ToLower(nc), strings.ToLower(prefix)) {
				return nc
			}
		}
		return ""
	}
	for _, p := range s.partitions {
		var base string
		switch p {
		case "domain":
			if nc := find("DC=DomainDnsZones,"); nc != "" {
				base = "CN=MicrosoftDNS," + nc
			}
		case "forest":
			if nc := find("DC=ForestDnsZones,"); nc != "" {
				base = "CN=MicrosoftDNS," + nc
			}
		case "legacy":
			if def != "" {
				base = "CN=MicrosoftDNS,CN=System," + def
			}
		}
		if base == "" {
			missing = append(missing, p)
			continue
		}
		bases = append(bases, base)
	}
	return bases, missing
}

func (s *Source) zoneWanted(name string) bool {
	match := func(globs []string) bool {
		for _, g := range globs {
			if ok, _ := path.Match(normalizeZone(g), name); ok {
				return true
			}
		}
		return false
	}
	if len(s.include) > 0 && !match(s.include) {
		return false
	}
	return !match(s.exclude)
}

func normalizeZone(s string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
}

// readZone reads and decodes every node of one zone.
func readZone(c Conn, z zoneRef) (source.Zone, error) {
	nodes, err := c.Search(z.dn, ScopeOneLevel, "(objectClass=dnsNode)",
		[]string{"dc", "dnsRecord", "whenCreated", "whenChanged"})
	if err != nil {
		return source.Zone{}, err
	}
	out := source.Zone{Name: z.name}
	for _, n := range nodes {
		recs, tomb, err := decodeNode(z.name, n)
		if err != nil {
			return source.Zone{}, fmt.Errorf("node %q: %w", n.First("dc"), err)
		}
		out.Records = append(out.Records, recs...)
		if tomb != nil {
			out.Tombstones = append(out.Tombstones, *tomb)
		}
	}
	return out, nil
}

// decodeNode turns a dnsNode entry into records, or a tombstone when the node
// holds no live records but a deletion marker.
func decodeNode(zone string, n Entry) ([]source.Record, *source.Tombstone, error) {
	rel := strings.ToLower(n.First("dc"))
	if rel == "" {
		return nil, nil, errors.New("entry has no dc attribute")
	}
	fqdn := rel + "." + zone
	if rel == "@" {
		fqdn = zone
	}
	created := parseGeneralizedTime(n.First("whenCreated"))
	changed := parseGeneralizedTime(n.First("whenChanged"))

	byType := map[string]*source.Record{}
	var order []string
	var deleted time.Time
	for _, raw := range n.Values["dnsrecord"] {
		r, err := parseRecord(raw)
		if err != nil {
			return nil, nil, err
		}
		if r.Type == typeTombstone {
			if t, err := r.tombstoneTime(); err == nil {
				deleted = t
			}
			continue
		}
		typ, val, ok, err := r.value()
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			continue
		}
		rec := byType[typ]
		if rec == nil {
			rec = &source.Record{Zone: zone, Name: fqdn, Type: typ, Created: created, Changed: changed}
			byType[typ] = rec
			order = append(order, typ)
		}
		rec.Values = append(rec.Values, val)
	}
	if len(byType) == 0 {
		if !deleted.IsZero() {
			return nil, &source.Tombstone{Zone: zone, Name: fqdn, At: deleted}, nil
		}
		return nil, nil, nil
	}
	recs := make([]source.Record, 0, len(order))
	for _, t := range order {
		sort.Strings(byType[t].Values)
		recs = append(recs, *byType[t])
	}
	return recs, nil, nil
}

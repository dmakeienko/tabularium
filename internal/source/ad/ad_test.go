package ad

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/source"
)

// --- helpers that encode MS-DNSP records -------------------------------

func rec(typ uint16, data []byte) []byte {
	b := make([]byte, headerLen+len(data))
	binary.LittleEndian.PutUint16(b[0:], uint16(len(data)))
	binary.LittleEndian.PutUint16(b[2:], typ)
	b[4] = 5
	binary.BigEndian.PutUint32(b[12:], 3600)
	copy(b[headerLen:], data)
	return b
}

func recA(ip [4]byte) []byte { return rec(typeA, ip[:]) }

func recCNAME(name string) []byte {
	labels := strings.Split(name, ".")
	data := []byte{byte(len(name) + 2), byte(len(labels))}
	for _, l := range labels {
		data = append(data, byte(len(l)))
		data = append(data, l...)
	}
	return rec(typeCNAME, append(data, 0))
}

func recTXT(parts ...string) []byte {
	var data []byte
	for _, p := range parts {
		data = append(data, byte(len(p)))
		data = append(data, p...)
	}
	return rec(typeTXT, data)
}

func recTombstone(t time.Time) []byte {
	const epochDiff = 11644473600
	ticks := uint64(t.Unix()+epochDiff) * 10_000_000
	d := make([]byte, 8)
	binary.LittleEndian.PutUint64(d, ticks)
	return rec(typeTombstone, d)
}

func node(dc string, created string, recs ...[]byte) Entry {
	return Entry{DN: "DC=" + dc + ",DC=zone", Values: map[string][][]byte{
		"dc": {[]byte(dc)}, "dnsrecord": recs, "whencreated": {[]byte(created)}, "whenchanged": {[]byte(created)},
	}}
}

// --- parser ------------------------------------------------------------

func TestDecodeRecords(t *testing.T) {
	e := node("web", "20260101120000.0Z",
		recA([4]byte{192, 0, 2, 10}), recA([4]byte{192, 0, 2, 9}),
		recTXT(`"heritage=external-dns,`, `external-dns/owner=prod-alpha"`),
		rec(2, []byte{1, 2, 3}), // NS is ignored
	)
	recs, tomb, err := decodeNode("example.com", e)
	if err != nil || tomb != nil {
		t.Fatal(err, tomb)
	}
	if len(recs) != 2 {
		t.Fatalf("records: %+v", recs)
	}
	a := recs[0]
	if a.Type != "A" || a.Name != "web.example.com" || strings.Join(a.Values, ",") != "192.0.2.10,192.0.2.9" && strings.Join(a.Values, ",") != "192.0.2.9,192.0.2.10" {
		t.Errorf("A: %+v", a)
	}
	if a.Created.Year() != 2026 || a.Created.IsZero() {
		t.Errorf("created: %v", a.Created)
	}
	if recs[1].Type != "TXT" || recs[1].Values[0] != `"heritage=external-dns,external-dns/owner=prod-alpha"` {
		t.Errorf("TXT: %+v", recs[1])
	}
}

func TestDecodeCNAMEAndApex(t *testing.T) {
	e := node("@", "20260101120000.0Z", recCNAME("Target.Example.Com"))
	recs, _, err := decodeNode("example.com", e)
	if err != nil || len(recs) != 1 || recs[0].Name != "example.com" || recs[0].Values[0] != "target.example.com" {
		t.Fatalf("%+v %v", recs, err)
	}
}

func TestDecodeTombstone(t *testing.T) {
	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	recs, tomb, err := decodeNode("example.com", node("gone", "20260101120000.0Z", recTombstone(when)))
	if err != nil || len(recs) != 0 || tomb == nil || !tomb.At.Equal(when) || tomb.Name != "gone.example.com" {
		t.Fatalf("%+v %+v %v", recs, tomb, err)
	}
	// A node that was re-created has live records and no tombstone result.
	recs, tomb, _ = decodeNode("example.com", node("back", "20260101120000.0Z", recTombstone(when), recA([4]byte{192, 0, 2, 1})))
	if len(recs) != 1 || tomb != nil {
		t.Fatalf("%+v %+v", recs, tomb)
	}
}

func TestDecodeMalformed(t *testing.T) {
	if _, _, err := decodeNode("example.com", node("x", "", []byte{1, 2, 3})); err == nil {
		t.Error("short record must fail")
	}
	trunc := rec(typeA, []byte{1, 2, 3, 4})
	binary.LittleEndian.PutUint16(trunc[0:], 200)
	if _, _, err := decodeNode("example.com", node("x", "", trunc)); err == nil {
		t.Error("overlong data length must fail")
	}
	if _, _, err := decodeNode("example.com", node("x", "", rec(typeA, []byte{1, 2}))); err == nil {
		t.Error("short A must fail")
	}
	if _, _, err := decodeNode("example.com", node("x", "", rec(typeCNAME, []byte{9, 3, 200}))); err == nil {
		t.Error("truncated CNAME must fail")
	}
	if _, _, err := decodeNode("example.com", Entry{Values: map[string][][]byte{}}); err == nil {
		t.Error("missing dc must fail")
	}
}

// --- source against a fake directory -----------------------------------

type fakeConn struct {
	root    Entry
	zones   map[string][]Entry // base DN -> zone entries
	nodes   map[string][]Entry // zone DN -> nodes
	failDN  map[string]bool
	searchN *int
}

func (f *fakeConn) Close() {}
func (f *fakeConn) Search(base string, scope Scope, filter string, attrs []string) ([]Entry, error) {
	*f.searchN++
	switch {
	case scope == ScopeBase && base == "":
		return []Entry{f.root}, nil
	case f.failDN[base]:
		return nil, errors.New("simulated failure")
	case strings.Contains(filter, "dnsZone"):
		if z, ok := f.zones[base]; ok {
			return z, nil
		}
		return nil, errors.New("no such object")
	case strings.Contains(filter, "dnsNode"):
		return f.nodes[base], nil
	}
	return nil, errors.New("unexpected search")
}

func zoneEntry(name string) Entry {
	return Entry{DN: "DC=" + name + ",CN=MicrosoftDNS,X", Values: map[string][][]byte{"dc": {[]byte(name)}}}
}

func newFake(n *int) *fakeConn {
	root := Entry{Values: map[string][][]byte{
		"namingcontexts":       {[]byte("DC=example,DC=com"), []byte("DC=DomainDnsZones,DC=example,DC=com"), []byte("DC=ForestDnsZones,DC=example,DC=com")},
		"defaultnamingcontext": {[]byte("DC=example,DC=com")},
	}}
	return &fakeConn{
		root: root,
		zones: map[string][]Entry{
			"CN=MicrosoftDNS,DC=DomainDnsZones,DC=example,DC=com": {zoneEntry("example.com"), zoneEntry("_msdcs.example.com"), zoneEntry("..TrustAnchors"), zoneEntry("RootDNSServers")},
			"CN=MicrosoftDNS,DC=ForestDnsZones,DC=example,DC=com": {zoneEntry("_msdcs.example.com"), zoneEntry("other.example.net")},
		},
		nodes: map[string][]Entry{
			"DC=example.com,CN=MicrosoftDNS,X": {
				node("www", "20260101120000.0Z", recA([4]byte{192, 0, 2, 1})),
				node("old", "20260101120000.0Z", recTombstone(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))),
			},
			"DC=other.example.net,CN=MicrosoftDNS,X": {node("x", "20260101120000.0Z", recA([4]byte{192, 0, 2, 2}))},
		},
		failDN:  map[string]bool{},
		searchN: n,
	}
}

func adCfg(include, exclude []string) config.Source {
	return config.Source{Name: "corp", Kind: config.KindActiveDirectory, ZonesInclude: include, ZonesExclude: exclude,
		LDAP: &config.LDAP{URLs: []string{"ldaps://dc1.example.com", "ldaps://dc2.example.com"}}}
}

func TestReadFiltersZones(t *testing.T) {
	n := 0
	f := newFake(&n)
	s := NewWithDialer(adCfg(nil, []string{"_msdcs.example.com."}), func(context.Context, string) (Conn, error) { return f, nil })
	res, err := s.Read(context.Background())
	if err != nil || !res.Complete {
		t.Fatal(err, res.Complete)
	}
	var names []string
	for _, z := range res.Zones {
		names = append(names, z.Name)
		if z.Err != nil {
			t.Errorf("%s: %v", z.Name, z.Err)
		}
	}
	if strings.Join(names, ",") != "example.com,other.example.net" {
		t.Fatalf("zones: %v", names)
	}
	z := res.Zones[0]
	if len(z.Records) != 1 || z.Records[0].Name != "www.example.com" || len(z.Tombstones) != 1 || z.Tombstones[0].Name != "old.example.com" {
		t.Fatalf("zone: %+v", z)
	}
}

func TestReadIncludeGlob(t *testing.T) {
	n := 0
	s := NewWithDialer(adCfg([]string{"*.example.net"}, nil), func(context.Context, string) (Conn, error) { return newFake(&n), nil })
	res, err := s.Read(context.Background())
	if err != nil || len(res.Zones) != 1 || res.Zones[0].Name != "other.example.net" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestReadFailsOverToSecondDC(t *testing.T) {
	n := 0
	calls := 0
	s := NewWithDialer(adCfg(nil, []string{"_msdcs.example.com"}), func(_ context.Context, u string) (Conn, error) {
		calls++
		if strings.Contains(u, "dc1") {
			return nil, errors.New("connection refused")
		}
		return newFake(&n), nil
	})
	res, err := s.Read(context.Background())
	if err != nil || len(res.Zones) != 2 || calls != 2 {
		t.Fatalf("%+v %v calls=%d", res, err, calls)
	}
}

func TestReadZoneFailureIsReportedPerZone(t *testing.T) {
	n := 0
	f := newFake(&n)
	f.failDN["DC=other.example.net,CN=MicrosoftDNS,X"] = true
	s := NewWithDialer(adCfg(nil, []string{"_msdcs.example.com"}), func(context.Context, string) (Conn, error) { return f, nil })
	res, err := s.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var okZone, badZone *source.Zone
	for i := range res.Zones {
		if res.Zones[i].Err != nil {
			badZone = &res.Zones[i]
		} else {
			okZone = &res.Zones[i]
		}
	}
	if okZone == nil || badZone == nil || badZone.Name != "other.example.net" || len(badZone.Records) != 0 {
		t.Fatalf("%+v", res.Zones)
	}
}

func TestReadAllServersDown(t *testing.T) {
	s := NewWithDialer(adCfg(nil, nil), func(context.Context, string) (Conn, error) { return nil, errors.New("down") })
	if _, err := s.Read(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestMissingPartitionMakesListingIncomplete(t *testing.T) {
	n := 0
	f := newFake(&n)
	f.root.Values["namingcontexts"] = f.root.Values["namingcontexts"][:2] // no ForestDnsZones
	s := NewWithDialer(adCfg(nil, nil), func(context.Context, string) (Conn, error) { return f, nil })
	res, err := s.Read(context.Background())
	if err != nil || res.Complete {
		t.Fatalf("complete=%v err=%v", res.Complete, err)
	}
}

func TestPartitionLegacy(t *testing.T) {
	n := 0
	f := newFake(&n)
	f.zones["CN=MicrosoftDNS,CN=System,DC=example,DC=com"] = []Entry{zoneEntry("legacy.example.com")}
	f.nodes["DC=legacy.example.com,CN=MicrosoftDNS,X"] = []Entry{node("a", "", recA([4]byte{192, 0, 2, 5}))}
	cfg := adCfg(nil, nil)
	cfg.Partitions = []string{"legacy"}
	s := NewWithDialer(cfg, func(context.Context, string) (Conn, error) { return f, nil })
	res, err := s.Read(context.Background())
	if err != nil || len(res.Zones) != 1 || res.Zones[0].Name != "legacy.example.com" || len(res.Zones[0].Records) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

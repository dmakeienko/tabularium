package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/dmakeienko/tabularium/internal/classify"
	"github.com/dmakeienko/tabularium/internal/source"
)

var t0 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func cand(host, service, cluster string) classify.Candidate {
	return classify.Candidate{Source: "dns", Zone: "example.com", Key: host, Host: host, URL: "https://" + host,
		Service: service, Cluster: cluster, Labels: map[string]string{}}
}

func read(zones ...string) Coverage {
	c := Coverage{Read: map[string]bool{}, Listed: map[string]bool{}, Complete: true}
	for _, z := range zones {
		c.Read[z] = true
		c.Listed[z] = true
	}
	return c
}

func sync(t *testing.T, s *Store, now time.Time, cov Coverage, cands ...classify.Candidate) Stats {
	t.Helper()
	st, err := s.Reconcile(context.Background(), SyncInput{Source: "dns", Candidates: cands, Coverage: cov, Now: now, NewWindow: 7 * 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func get(t *testing.T, s *Store, host string) Endpoint {
	t.Helper()
	all, err := s.Endpoints(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if e.Host == host {
			return e
		}
	}
	t.Fatalf("%s not stored", host)
	return Endpoint{}
}

func changes(t *testing.T, s *Store) []Change {
	t.Helper()
	c, err := s.Changes(context.Background(), time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFirstImportIsNotNew(t *testing.T) {
	s := open(t)
	recent := cand("recent.example.com", "a", "")
	recent.Created = t0.Add(-24 * time.Hour)
	old := cand("old.example.com", "b", "")
	old.Created = t0.Add(-90 * 24 * time.Hour)
	sync(t, s, t0, read("example.com"), recent, old, cand("nostamp.example.com", "c", ""))

	if !get(t, s, "recent.example.com").Initial || !get(t, s, "nostamp.example.com").Initial {
		t.Error("first import rows must be initial")
	}
	ch := changes(t, s)
	if len(ch) != 1 || ch[0].Host != "recent.example.com" || !ch[0].At.Equal(recent.Created) {
		t.Fatalf("only the recent source timestamp may be logged: %+v", ch)
	}

	// A later arrival in an imported zone is genuinely new and logged.
	sync(t, s, t0.Add(time.Hour), read("example.com"), recent, old, cand("nostamp.example.com", "c", ""), cand("fresh.example.com", "d", ""))
	if e := get(t, s, "fresh.example.com"); e.Initial {
		t.Error("fresh must not be initial")
	}
	if got := changes(t, s); len(got) != 2 || got[0].Host != "fresh.example.com" || got[0].Kind != ChangeAdded {
		t.Fatalf("%+v", got)
	}
}

func TestRemovalNeedsTwoSuccessfulReads(t *testing.T) {
	s := open(t)
	a, b := cand("a.example.com", "a", ""), cand("b.example.com", "b", "")
	sync(t, s, t0, read("example.com"), a, b)

	sync(t, s, t0.Add(1*time.Hour), read("example.com"), a) // first miss
	if !get(t, s, "b.example.com").RemovedAt.IsZero() {
		t.Fatal("one miss must not remove")
	}
	// A failed read in between neither counts nor resets.
	sync(t, s, t0.Add(2*time.Hour), Coverage{}, a)
	if !get(t, s, "b.example.com").RemovedAt.IsZero() {
		t.Fatal("uncovered cycle must not remove")
	}
	st := sync(t, s, t0.Add(3*time.Hour), read("example.com"), a) // second miss
	e := get(t, s, "b.example.com")
	if st.Removed != 1 || !e.RemovedAt.Equal(t0.Add(3*time.Hour)) {
		t.Fatalf("removed=%d at=%v", st.Removed, e.RemovedAt)
	}
	if ch := changes(t, s); ch[0].Kind != ChangeRemoved || ch[0].Host != "b.example.com" {
		t.Fatalf("%+v", ch)
	}
}

func TestSeenAgainResetsMisses(t *testing.T) {
	s := open(t)
	a := cand("a.example.com", "a", "")
	sync(t, s, t0, read("example.com"), a)
	sync(t, s, t0.Add(time.Hour), read("example.com"))      // miss 1
	sync(t, s, t0.Add(2*time.Hour), read("example.com"), a) // back
	sync(t, s, t0.Add(3*time.Hour), read("example.com"))    // miss 1 again
	if !get(t, s, "a.example.com").RemovedAt.IsZero() {
		t.Fatal("misses must restart after the endpoint is seen again")
	}
}

func TestFailedZoneNeverRemoves(t *testing.T) {
	s := open(t)
	sync(t, s, t0, read("example.com"), cand("a.example.com", "a", ""))
	for i := 1; i <= 5; i++ {
		// The zone is listed but was not read; the listing is complete.
		cov := Coverage{Read: map[string]bool{}, Listed: map[string]bool{"example.com": true}, Complete: true}
		sync(t, s, t0.Add(time.Duration(i)*time.Hour), cov)
	}
	if !get(t, s, "a.example.com").RemovedAt.IsZero() {
		t.Fatal("an unreadable zone must keep its endpoints")
	}
}

func TestVanishedZoneRemoves(t *testing.T) {
	s := open(t)
	sync(t, s, t0, read("example.com"), cand("a.example.com", "a", ""))
	other := Coverage{Read: map[string]bool{"other.net": true}, Listed: map[string]bool{"other.net": true}, Complete: true}
	sync(t, s, t0.Add(time.Hour), other)
	sync(t, s, t0.Add(2*time.Hour), other)
	if get(t, s, "a.example.com").RemovedAt.IsZero() {
		t.Fatal("endpoints of a zone that is gone from a complete listing must be removed")
	}
	// With an incomplete listing nothing is assumed.
	s2 := open(t)
	sync(t, s2, t0, read("example.com"), cand("a.example.com", "a", ""))
	incomplete := other
	incomplete.Complete = false
	sync(t, s2, t0.Add(time.Hour), incomplete)
	sync(t, s2, t0.Add(2*time.Hour), incomplete)
	if !get(t, s2, "a.example.com").RemovedAt.IsZero() {
		t.Fatal("incomplete listing must not remove")
	}
}

func TestTombstoneRemovesImmediately(t *testing.T) {
	s := open(t)
	sync(t, s, t0, read("example.com"), cand("a.example.com", "a", ""))
	deleted := t0.Add(30 * time.Minute)
	_, err := s.Reconcile(context.Background(), SyncInput{Source: "dns", Coverage: read("example.com"), Now: t0.Add(time.Hour),
		Tombstones: []source.Tombstone{{Zone: "example.com", Name: "a.example.com", At: deleted}}})
	if err != nil {
		t.Fatal(err)
	}
	if e := get(t, s, "a.example.com"); !e.RemovedAt.Equal(deleted) {
		t.Fatalf("removed at %v, want the tombstone time", e.RemovedAt)
	}
	if ch := changes(t, s); ch[0].Kind != ChangeRemoved || !ch[0].At.Equal(deleted) {
		t.Fatalf("%+v", ch)
	}
}

func TestReturnAndRelabel(t *testing.T) {
	s := open(t)
	a := cand("a.example.com", "argocd", "alpha")
	sync(t, s, t0, read("example.com"), a)
	sync(t, s, t0.Add(time.Hour), read("example.com"))
	sync(t, s, t0.Add(2*time.Hour), read("example.com")) // removed
	first := get(t, s, "a.example.com").FirstSeen

	sync(t, s, t0.Add(3*time.Hour), read("example.com"), a)
	e := get(t, s, "a.example.com")
	if !e.RemovedAt.IsZero() || !e.FirstSeen.Equal(first) {
		t.Fatalf("revived endpoint keeps first_seen: %+v", e)
	}

	a.Cluster = "beta"
	st := sync(t, s, t0.Add(4*time.Hour), read("example.com"), a)
	if st.Relabelled != 1 {
		t.Fatalf("%+v", st)
	}
	ch := changes(t, s)
	if ch[0].Kind != ChangeRelabelled || ch[0].Cluster != "beta" || ch[0].Detail == "" {
		t.Fatalf("%+v", ch[0])
	}
	if got := sync(t, s, t0.Add(5*time.Hour), read("example.com"), a); got.Relabelled != 0 || got.Unchanged != 1 {
		t.Fatalf("stable endpoint must not log: %+v", got)
	}
}

func TestStaticEntriesVanishWithConfig(t *testing.T) {
	s := open(t)
	c := classify.Candidate{Source: "static", Key: "https://x.example.com", Host: "x.example.com", URL: "https://x.example.com", Service: "x", Labels: map[string]string{}}
	in := SyncInput{Source: "static", Static: true, Candidates: []classify.Candidate{c}, Now: t0, NewWindow: time.Hour}
	if _, err := s.Reconcile(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if e := get(t, s, "x.example.com"); !e.Initial {
		t.Error("static entries are never new")
	}
	if len(changes(t, s)) != 0 {
		t.Error("static entries are not logged")
	}
	in.Candidates = nil
	if _, err := s.Reconcile(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.Endpoints(context.Background()); len(all) != 0 {
		t.Fatalf("static entry should be gone: %+v", all)
	}
}

func TestPurgeAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	sync(t, s, t0, read("example.com"), cand("a.example.com", "a", ""))
	sync(t, s, t0.Add(time.Hour), read("example.com"))
	sync(t, s, t0.Add(2*time.Hour), read("example.com"))
	if err := s.Purge(context.Background(), t0.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if all, _ := s.Endpoints(context.Background()); len(all) != 0 {
		t.Fatalf("purge should drop old removed endpoints: %+v", all)
	}
	if len(changes(t, s)) != 0 {
		t.Fatal("purge should drop old changes")
	}
	_ = s.Close()
	s2, err := Open(path) // migrations are idempotent
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
}

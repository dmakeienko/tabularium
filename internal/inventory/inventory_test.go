package inventory

import (
	"testing"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/store"
)

var now = time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)

func snap(t *testing.T, cfgYAML string, eps ...store.Endpoint) *Model {
	t.Helper()
	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	return (&Snapshot{At: now, Config: cfg, Endpoints: eps}).Model()
}

func ep(host, svc, cluster string, mod func(*store.Endpoint)) store.Endpoint {
	e := store.Endpoint{Source: "dns", Key: host, Host: host, URL: "https://" + host, Service: svc, Cluster: cluster,
		FirstSeen: now.Add(-30 * 24 * time.Hour), LastSeen: now}
	if mod != nil {
		mod(&e)
	}
	return e
}

func stateOf(m *Model, host string) string {
	for _, e := range m.Endpoints {
		if e.Host == host {
			return e.State
		}
	}
	return "(absent)"
}

func TestStates(t *testing.T) {
	m := snap(t, "sources: [{name: manual, kind: static}]\n",
		// created recently according to the source
		ep("a.example.com", "a", "", func(e *store.Endpoint) { e.SourceCreated = now.Add(-time.Hour) }),
		// old creation time, but first seen just now: not new
		ep("b.example.com", "b", "", func(e *store.Endpoint) { e.SourceCreated = now.Add(-90 * 24 * time.Hour); e.FirstSeen = now }),
		// no source time, first import: not new
		ep("c.example.com", "c", "", func(e *store.Endpoint) { e.Initial = true; e.FirstSeen = now }),
		// no source time, later arrival: new
		ep("d.example.com", "d", "", func(e *store.Endpoint) { e.FirstSeen = now.Add(-2 * time.Hour) }),
		// static entries are never new
		ep("e.example.com", "e", "", func(e *store.Endpoint) { e.Source = "manual"; e.FirstSeen = now }),
		// removed recently: visible; long ago: hidden
		ep("f.example.com", "f", "", func(e *store.Endpoint) { e.RemovedAt = now.Add(-24 * time.Hour) }),
		ep("g.example.com", "g", "", func(e *store.Endpoint) { e.RemovedAt = now.Add(-10 * 24 * time.Hour) }),
	)
	want := map[string]string{
		"a.example.com": StateNew, "b.example.com": StateActive, "c.example.com": StateActive, "d.example.com": StateNew,
		"e.example.com": StateActive, "f.example.com": StateRemoved, "g.example.com": "(absent)",
	}
	for host, state := range want {
		if got := stateOf(m, host); got != state {
			t.Errorf("%s: %s, want %s", host, got, state)
		}
	}
}

func TestExpectationsAndOverrides(t *testing.T) {
	m := snap(t, `
clusters:
  - {name: a, labels: {type: platform}}
  - {name: b, labels: {type: platform}}
  - {name: c, labels: {type: shared}}
  - {name: gone, labels: {type: platform}, retired: true}
expected: {platform: [argocd, logs], shared: [argocd]}
overrides:
  b: {remove: [logs], add: [extra]}
`, ep("argocd.a.example.com", "argocd", "a", nil))
	byName := map[string]Cluster{}
	for _, c := range m.Clusters {
		byName[c.Name] = c
	}
	if got := byName["a"].Missing; len(got) != 1 || got[0] != "logs" {
		t.Errorf("a missing: %v", got)
	}
	if got := byName["b"].Expected; len(got) != 2 || got[0] != "argocd" || got[1] != "extra" {
		t.Errorf("b expected: %v", got)
	}
	if got := byName["c"].Missing; len(got) != 1 || got[0] != "argocd" {
		t.Errorf("c missing: %v", got)
	}
	if got := byName["gone"].Expected; len(got) != 0 {
		t.Errorf("retired cluster must expect nothing: %v", got)
	}
	// a:logs, b:argocd, b:extra, c:argocd
	if m.MissingAll != 4 {
		t.Errorf("missing total %d", m.MissingAll)
	}
}

func TestCategoryOrder(t *testing.T) {
	less := categoryOrder([]string{"Platform", "Apps"})
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Platform", "Apps", true}, {"Apps", "Platform", false},
		{"Apps", "Zeta", true},  // configured before unlisted
		{"Alpha", "Zeta", true}, // unlisted: alphabetical
		{"Zeta", "Other", true}, // "Other" goes last
		{"Other", "Alpha", false},
	} {
		if got := less(tc.a, tc.b); got != tc.want {
			t.Errorf("less(%s,%s)=%v", tc.a, tc.b, got)
		}
	}
}

func TestSelectFilters(t *testing.T) {
	m := snap(t, "services: [{key: argocd, title: Argo CD, category: Platform}]\nclusters: [{name: a}]\n",
		ep("argocd.a.example.com", "argocd", "a", nil),
		ep("wiki.example.com", "wiki", "", nil),
		ep("odd.example.com", "", "", func(e *store.Endpoint) { e.Unassigned = "no-service" }),
	)
	cases := map[string]Filter{
		"argocd.a.example.com": {Cluster: "a"}, "wiki.example.com": {Cluster: "-", Service: "wiki"},
		"odd.example.com": {Unassigned: true},
	}
	for host, f := range cases {
		got := m.Select(f)
		if len(got) != 1 || got[0].Host != host {
			t.Errorf("%+v: %+v", f, got)
		}
	}
	if got := m.Select(Filter{Q: "argo   CD"}); len(got) != 1 {
		t.Errorf("multi-word search over the service title: %d", len(got))
	}
	if got := m.Select(Filter{Q: "nothing"}); len(got) != 0 {
		t.Errorf("no match: %d", len(got))
	}
}

func TestServicePathOnlyForDiscoveredEndpoints(t *testing.T) {
	m := snap(t, "services: [{key: app, path: /login}]\nsources: [{name: manual, kind: static}]\n",
		ep("app.example.com", "app", "", nil),
		ep("app2.example.com", "app", "", func(e *store.Endpoint) { e.Source = "manual" }),
	)
	for _, e := range m.Endpoints {
		want := "https://" + e.Host
		if e.Source == "dns" {
			want += "/login"
		}
		if e.Link != want {
			t.Errorf("%s link %s, want %s", e.Host, e.Link, want)
		}
	}
}

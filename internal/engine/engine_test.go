package engine

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/inventory"
	"github.com/dmakeienko/tabularium/internal/source"
	"github.com/dmakeienko/tabularium/internal/store"
)

const baseCfg = `
clusters:
  - {name: prod-k8s-alpha, labels: {type: platform, env: prod}, dns_owners: [prod-alpha]}
  - {name: shared-k8s-beta, labels: {type: shared, env: prod}, ingress_ips: [192.0.2.0/28]}
  - {name: old-k8s-gamma, retired: true}
services:
  - {key: argocd, title: Argo CD, category: Platform}
  - {key: prometheus, title: Prometheus, category: Platform}
  - {key: logs, title: Logs, category: Platform}
  - {key: grafana, title: Grafana, category: Observability}
categories: [Platform, Observability]
expected_by: type
expected:
  platform: [argocd, prometheus, logs]
  shared: [argocd, prometheus]
matrix: {group_columns_by: [type, env]}
sources:
  - {name: dns, kind: activedirectory, ldap: {urls: ['ldaps://dc.example.com'], bind_dn: 'cn=x', password_env: PW}}
rules:
  - {name: noise, match: '^(test|tmp)-', action: exclude}
  - name: per-cluster
    match: '^(?P<cluster>[a-z]+-k8s-[a-z]+)-(?P<service>[a-z0-9-]+)\.example\.com$'
  - name: global
    match: '^(?P<service>[a-z0-9-]+)\.example\.com$'
    require: [owner_or_ingress_ip]
static:
  - {url: 'https://wiki.example.com', service: wiki, category: Collaboration}
`

type fakeSource struct {
	mu    sync.Mutex
	zones []source.Zone
	err   error
}

func (f *fakeSource) Name() string { return "dns" }
func (f *fakeSource) Kind() string { return config.KindActiveDirectory }
func (f *fakeSource) Read(context.Context) (source.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return source.Result{}, f.err
	}
	return source.Result{Zones: f.zones, Complete: true}, nil
}
func (f *fakeSource) set(zones ...source.Zone) {
	f.mu.Lock()
	f.zones, f.err = zones, nil
	f.mu.Unlock()
}

func a(name, ip string) source.Record {
	return source.Record{Zone: "example.com", Name: name, Type: "A", Values: []string{ip}}
}
func owner(name, id string) source.Record {
	return source.Record{Zone: "example.com", Name: name, Type: "TXT",
		Values: []string{"heritage=external-dns,external-dns/owner=" + id + ",external-dns/resource=ingress/x/y"}}
}
func zone(recs ...source.Record) source.Zone { return source.Zone{Name: "example.com", Records: recs} }

type harness struct {
	t    *testing.T
	e    *Engine
	src  *fakeSource
	path string
	now  time.Time
}

func newHarness(t *testing.T, cfg string) *harness {
	t.Helper()
	h := &harness{t: t, src: &fakeSource{}, now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	h.path = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(h.path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.e, err = New(Options{
		ConfigPath: h.path, Store: st, Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		Factory: func(config.Source) (source.Source, error) { return h.src, nil },
		Now:     func() time.Time { return h.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *harness) cycle(after time.Duration) *inventory.Model {
	h.t.Helper()
	h.now = h.now.Add(after)
	h.e.Sync(context.Background(), true)
	return h.e.Snapshot().Model()
}

func cell(t *testing.T, m *inventory.Model, svc, cluster string) inventory.MatrixCell {
	t.Helper()
	ci := -1
	for i, c := range m.Matrix.Columns {
		if c.Name == cluster {
			ci = i
		}
	}
	for _, r := range m.Matrix.Rows {
		if r.Service == svc {
			return r.Cells[ci]
		}
	}
	t.Fatalf("service %s not in matrix", svc)
	return inventory.MatrixCell{}
}

func initial() []source.Record {
	return []source.Record{
		a("prod-k8s-alpha-argocd.example.com", "198.51.100.1"),
		a("prod-k8s-alpha-prometheus.example.com", "198.51.100.1"),
		a("shared-k8s-beta-argocd.example.com", "192.0.2.5"),
		a("shared-k8s-beta-prometheus.example.com", "192.0.2.5"),
		a("grafana.example.com", "198.51.100.2"), owner("grafana.example.com", "prod-alpha"),
		a("jira.example.com", "198.51.100.3"),   // no evidence: not an endpoint
		a("test-x.example.com", "198.51.100.4"), // noise
	}
}

func TestEndToEnd(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.src.set(zone(initial()...))
	m := h.cycle(0)

	if !h.e.Snapshot().Ready {
		t.Fatal("snapshot must be ready after the first cycle")
	}
	if c := cell(t, m, "argocd", "prod-k8s-alpha"); len(c.Endpoints) != 1 || c.Missing || !c.Expected {
		t.Errorf("argocd/alpha: %+v", c)
	}
	// logs is expected on platform clusters but does not exist.
	if c := cell(t, m, "logs", "prod-k8s-alpha"); !c.Missing || len(c.Endpoints) != 0 {
		t.Errorf("logs/alpha must be missing: %+v", c)
	}
	// logs is not expected on shared clusters: no false alarm.
	if c := cell(t, m, "logs", "shared-k8s-beta"); c.Missing || c.Expected {
		t.Errorf("logs/beta must not be flagged: %+v", c)
	}
	// Retired cluster expects nothing.
	if c := cell(t, m, "argocd", "old-k8s-gamma"); c.Expected || c.Missing {
		t.Errorf("retired cluster: %+v", c)
	}
	if m.MissingAll != 1 {
		t.Errorf("missing cells: %d", m.MissingAll)
	}
	// Retired column goes last, groups follow the labels.
	cols := m.Matrix.Columns
	if cols[len(cols)-1].Name != "old-k8s-gamma" || m.Matrix.Groups[0].Label != "platform · prod" {
		t.Errorf("columns/groups: %+v %+v", cols, m.Matrix.Groups)
	}
	// Shared services: grafana (hosted on alpha) and the static wiki.
	var shared []string
	for _, g := range m.Shared {
		for _, e := range g.Endpoints {
			shared = append(shared, e.Host+"@"+e.HostedOn)
		}
	}
	if len(shared) != 2 || shared[0] != "grafana.example.com@prod-k8s-alpha" || shared[1] != "wiki.example.com@" {
		t.Errorf("shared: %v", shared)
	}
	// Nothing is new after the first import.
	for _, e := range m.Endpoints {
		if e.State == inventory.StateNew {
			t.Errorf("%s must not be new on first import", e.Host)
		}
	}
	if len(m.Changes) != 0 {
		t.Errorf("first import must not flood the change log: %+v", m.Changes)
	}

	// A new record appears: new badge, change log, matrix cell.
	h.src.set(zone(append(initial(), a("prod-k8s-alpha-logs.example.com", "198.51.100.1"))...))
	m = h.cycle(10 * time.Minute)
	c := cell(t, m, "logs", "prod-k8s-alpha")
	if len(c.Endpoints) != 1 || c.Endpoints[0].State != inventory.StateNew || c.Missing {
		t.Errorf("new logs endpoint: %+v", c)
	}
	if len(m.Changes) != 1 || m.Changes[0].Kind != "added" || m.Changes[0].Host != "prod-k8s-alpha-logs.example.com" {
		t.Errorf("changes: %+v", m.Changes)
	}
	if m.MissingAll != 0 {
		t.Errorf("missing cells after fix: %d", m.MissingAll)
	}
	// The badge expires with the window.
	m = h.cycle(8 * 24 * time.Hour)
	if got := cell(t, m, "logs", "prod-k8s-alpha").Endpoints[0].State; got != inventory.StateActive {
		t.Errorf("badge must expire, state=%s", got)
	}
}

func TestPartialFailureNeverRemoves(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.src.set(zone(initial()...))
	h.cycle(0)

	h.src.set(source.Zone{Name: "example.com", Err: errors.New("search failed")})
	for i := 0; i < 4; i++ {
		m := h.cycle(5 * time.Minute)
		if c := cell(t, m, "argocd", "prod-k8s-alpha"); len(c.Endpoints) != 1 {
			t.Fatalf("cycle %d: endpoint lost during a failed zone read", i)
		}
	}
	if st := h.e.Snapshot().Sources[0]; st.State != inventory.SourceDegraded || st.LastError == "" {
		t.Errorf("status: %+v", st)
	}
	// Total failure also keeps everything.
	h.src.mu.Lock()
	h.src.err = errors.New("all domain controllers down")
	h.src.mu.Unlock()
	for i := 0; i < 3; i++ {
		h.cycle(5 * time.Minute)
	}
	m := h.e.Snapshot().Model()
	if c := cell(t, m, "argocd", "prod-k8s-alpha"); len(c.Endpoints) != 1 {
		t.Fatal("endpoint lost after total source failure")
	}
	if st := h.e.Snapshot().Sources[0]; st.State != inventory.SourceError {
		t.Errorf("status: %+v", st)
	}
}

func TestRemovalAfterTwoReads(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.src.set(zone(initial()...))
	h.cycle(0)
	gone := initial()[2:] // drop both alpha endpoints
	h.src.set(zone(gone...))

	m := h.cycle(5 * time.Minute)
	if c := cell(t, m, "argocd", "prod-k8s-alpha"); len(c.Endpoints) != 1 {
		t.Fatal("one miss must not remove")
	}
	m = h.cycle(5 * time.Minute)
	c := cell(t, m, "argocd", "prod-k8s-alpha")
	if len(c.Endpoints) != 0 || len(c.Removed) != 1 || !c.Missing {
		t.Fatalf("after two misses: %+v", c)
	}
	// Removed endpoints stay visible for removed_window, then vanish.
	m = h.cycle(8 * 24 * time.Hour)
	for _, e := range m.Endpoints {
		if e.State == inventory.StateRemoved {
			t.Errorf("%s should have aged out", e.Host)
		}
	}
}

func TestConfigReload(t *testing.T) {
	h := newHarness(t, baseCfg)
	recs := append(initial(), a("prod-k8s-delta-argocd.example.com", "198.51.100.9"))
	h.src.set(zone(recs...))
	m := h.cycle(0)
	if len(m.Unassigned) != 1 || m.Unassigned[0].ClusterRaw != "prod-k8s-delta" {
		t.Fatalf("unknown cluster must be unassigned: %+v", m.Unassigned)
	}

	// Declaring the cluster resolves it without touching the source.
	newCfg := baseCfg + "\n"
	newCfg = replace(t, newCfg, "  - {name: old-k8s-gamma, retired: true}", "  - {name: old-k8s-gamma, retired: true}\n  - {name: prod-k8s-delta, labels: {type: platform, env: prod}}")
	write(t, h.path, newCfg)
	if !h.e.CheckConfig(context.Background()) {
		t.Fatal("valid change must be applied")
	}
	h.e.Sync(context.Background(), false)
	m = h.e.Snapshot().Model()
	if len(m.Unassigned) != 0 {
		t.Fatalf("still unassigned: %+v", m.Unassigned)
	}
	if c := cell(t, m, "argocd", "prod-k8s-delta"); len(c.Endpoints) != 1 {
		t.Errorf("delta argocd: %+v", c)
	}
	if h.e.Snapshot().ConfigError != "" {
		t.Error("no error expected")
	}

	// An invalid config is rejected; the last good one stays active.
	write(t, h.path, "clusterz: []\n")
	if h.e.CheckConfig(context.Background()) {
		t.Fatal("invalid config must not apply")
	}
	snap := h.e.Snapshot()
	if snap.ConfigError == "" || snap.ConfigReloadErrors != 1 || len(snap.Config.Clusters) != 4 {
		t.Fatalf("error=%q errors=%d clusters=%d", snap.ConfigError, snap.ConfigReloadErrors, len(snap.Config.Clusters))
	}
	h.e.CheckConfig(context.Background()) // the same broken file is reported once
	if h.e.Snapshot().ConfigReloadErrors != 1 {
		t.Error("a broken file must be counted once")
	}
	// Fixing the file clears the error.
	write(t, h.path, newCfg)
	if !h.e.CheckConfig(context.Background()) || h.e.Snapshot().ConfigError != "" {
		t.Fatal("fixed config must apply and clear the error")
	}
}

func TestRemovedSourceDropsItsEndpoints(t *testing.T) {
	h := newHarness(t, baseCfg)
	h.src.set(zone(initial()...))
	h.cycle(0)
	noAD := replace(t, baseCfg, "  - {name: dns, kind: activedirectory, ldap: {urls: ['ldaps://dc.example.com'], bind_dn: 'cn=x', password_env: PW}}\n", "")
	write(t, h.path, noAD)
	if !h.e.CheckConfig(context.Background()) {
		t.Fatal("apply")
	}
	h.e.Sync(context.Background(), false)
	for _, e := range h.e.Snapshot().Model().Endpoints {
		if e.Source == "dns" {
			t.Errorf("%s of a removed source is still listed", e.Host)
		}
	}
}

func TestInvalidInitialConfigFails(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	write(t, p, "nope: 1\n")
	if _, err := New(Options{ConfigPath: p}); err == nil {
		t.Fatal("an invalid first config must fail the start")
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replace(t *testing.T, s, old, new string) string {
	t.Helper()
	out := ""
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	t.Fatalf("%q not found", old)
	return out
}

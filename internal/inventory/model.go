package inventory

import (
	"sort"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/store"
)

// Endpoint states.
const (
	StateActive  = "active"
	StateNew     = "new"
	StateRemoved = "removed"
)

// Endpoint is the public form of a stored endpoint.
type Endpoint struct {
	ID            int64             `json:"id"`
	URL           string            `json:"url"`
	Link          string            `json:"link"`
	Host          string            `json:"host"`
	Service       string            `json:"service"`
	ServiceTitle  string            `json:"service_title"`
	Category      string            `json:"category"`
	Icon          string            `json:"icon,omitempty"`
	Cluster       string            `json:"cluster,omitempty"`
	ClusterTitle  string            `json:"cluster_title,omitempty"`
	ClusterRaw    string            `json:"cluster_raw,omitempty"`
	HostedOn      string            `json:"hosted_on,omitempty"`
	Labels        map[string]string `json:"labels"`
	Source        string            `json:"source"`
	Rule          string            `json:"rule,omitempty"`
	State         string            `json:"state"`
	Unassigned    string            `json:"unassigned,omitempty"`
	FirstSeen     time.Time         `json:"first_seen"`
	LastSeen      time.Time         `json:"last_seen"`
	SourceCreated *time.Time        `json:"source_created_at,omitempty"`
	RemovedAt     *time.Time        `json:"removed_at,omitempty"`
}

// Live reports whether the endpoint currently exists.
func (e Endpoint) Live() bool { return e.State != StateRemoved }

// Cluster is a declared cluster with its expectations.
type Cluster struct {
	Name     string            `json:"name"`
	Title    string            `json:"title"`
	Labels   map[string]string `json:"labels"`
	Aliases  []string          `json:"aliases,omitempty"`
	Retired  bool              `json:"retired"`
	Expected []string          `json:"expected"`
	Present  int               `json:"present"`
	Missing  []string          `json:"missing"`
	Group    string            `json:"group"`
}

// Service is a catalog entry, declared or discovered.
type Service struct {
	Key       string `json:"key"`
	Title     string `json:"title"`
	Category  string `json:"category"`
	Icon      string `json:"icon,omitempty"`
	Path      string `json:"path,omitempty"`
	Declared  bool   `json:"declared"`
	Endpoints int    `json:"endpoints"`
}

// Change is one change log entry.
type Change struct {
	At           time.Time `json:"at"`
	Kind         string    `json:"kind"`
	URL          string    `json:"url"`
	Host         string    `json:"host"`
	Service      string    `json:"service"`
	ServiceTitle string    `json:"service_title"`
	Cluster      string    `json:"cluster,omitempty"`
	Source       string    `json:"source"`
	Detail       string    `json:"detail,omitempty"`
}

// Model holds the derived views of one snapshot.
type Model struct {
	Now        time.Time
	Endpoints  []Endpoint // visible endpoints (removed ones only within removed_window)
	Clusters   []Cluster
	Services   []Service
	Categories []string
	Changes    []Change
	Matrix     Matrix
	Shared     []CategoryGroup
	Unassigned []Endpoint
	MissingAll int // number of missing expected cells
	svc        map[string]Service
	clusterIdx map[string]*Cluster
	newWindow  time.Duration
	retention  time.Duration
	staticName string
}

func buildModel(s *Snapshot) *Model {
	cfg := s.Config
	m := &Model{Now: s.At, svc: map[string]Service{}, clusterIdx: map[string]*Cluster{},
		newWindow: cfg.NewWindow.D(), retention: cfg.Retention.D(), staticName: cfg.StaticSource()}
	m.buildCatalog(cfg)
	clusterTitle := map[string]string{}
	for _, c := range cfg.Clusters {
		clusterTitle[c.Name] = c.Title
	}

	for _, e := range s.Endpoints {
		if !e.RemovedAt.IsZero() && s.At.Sub(e.RemovedAt) > cfg.RemovedWin.D() {
			continue
		}
		m.Endpoints = append(m.Endpoints, m.publicEndpoint(e, clusterTitle))
	}
	sort.SliceStable(m.Endpoints, func(i, j int) bool {
		a, b := m.Endpoints[i], m.Endpoints[j]
		if a.Host != b.Host {
			return a.Host < b.Host
		}
		return a.URL < b.URL
	})
	m.discoverServices()
	m.buildClusters(cfg)
	m.buildMatrix(cfg)
	m.buildShared()
	m.orderShared(cfg.Categories)
	for _, e := range m.Endpoints {
		if e.Unassigned != "" && e.Live() {
			m.Unassigned = append(m.Unassigned, e)
		}
	}
	for _, c := range s.Changes {
		m.Changes = append(m.Changes, Change{At: c.At, Kind: c.Kind, URL: c.URL, Host: c.Host, Service: c.Service,
			ServiceTitle: m.serviceOf(c.Service).Title, Cluster: c.Cluster, Source: c.Source, Detail: c.Detail})
	}
	return m
}

func (m *Model) buildCatalog(cfg *config.Config) {
	for _, s := range cfg.Services {
		m.svc[s.Key] = Service{Key: s.Key, Title: s.Title, Category: s.Category, Icon: s.Icon, Path: s.Path, Declared: true}
	}
}

func (m *Model) serviceOf(key string) Service {
	if s, ok := m.svc[key]; ok {
		return s
	}
	title := key
	if title == "" {
		title = "(no service)"
	}
	return Service{Key: key, Title: title, Category: config.DefaultCategory}
}

func (m *Model) publicEndpoint(e store.Endpoint, clusterTitle map[string]string) Endpoint {
	svc := m.serviceOf(e.Service)
	category := svc.Category
	if c := e.Labels["category"]; c != "" {
		category = c
	}
	out := Endpoint{
		ID: e.ID, URL: e.URL, Link: e.URL, Host: e.Host, Service: e.Service, ServiceTitle: svc.Title,
		Category: category, Icon: svc.Icon, Cluster: e.Cluster, ClusterTitle: clusterTitle[e.Cluster],
		ClusterRaw: e.ClusterRaw, HostedOn: e.HostedOn, Labels: e.Labels, Source: e.Source, Rule: e.Rule,
		Unassigned: e.Unassigned, FirstSeen: e.FirstSeen, LastSeen: e.LastSeen,
	}
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	if e.Source != m.staticName && svc.Path != "" {
		out.Link = strings.TrimRight(e.URL, "/") + svc.Path
	}
	if !e.SourceCreated.IsZero() {
		t := e.SourceCreated
		out.SourceCreated = &t
	}
	switch {
	case !e.RemovedAt.IsZero():
		t := e.RemovedAt
		out.RemovedAt = &t
		out.State = StateRemoved
	case e.Source == m.staticName:
		out.State = StateActive
	case !e.SourceCreated.IsZero():
		out.State = stateByAge(m.Now.Sub(e.SourceCreated), m.newWindow)
	case e.Initial:
		out.State = StateActive
	default:
		out.State = stateByAge(m.Now.Sub(e.FirstSeen), m.newWindow)
	}
	return out
}

func stateByAge(age, window time.Duration) string {
	if age <= window {
		return StateNew
	}
	return StateActive
}

// discoverServices fills Services and Categories from the catalog and from
// what has been found or expected.
func (m *Model) discoverServices() {
	counts := map[string]int{}
	for _, e := range m.Endpoints {
		if e.Live() && e.Service != "" {
			counts[e.Service]++
			if _, ok := m.svc[e.Service]; !ok {
				m.svc[e.Service] = Service{Key: e.Service, Title: e.Service, Category: config.DefaultCategory}
			}
		}
	}
	m.rebuildServiceList(counts)
}

func (m *Model) rebuildServiceList(counts map[string]int) {
	m.Services = m.Services[:0]
	for k, s := range m.svc {
		s.Endpoints = counts[k]
		m.svc[k] = s
		m.Services = append(m.Services, s)
	}
	sort.Slice(m.Services, func(i, j int) bool { return m.Services[i].Key < m.Services[j].Key })
}

// categoryLess orders categories: configured order, then alphabetical, with
// "Other" last.
func categoryOrder(cfg []string) func(a, b string) bool {
	rank := map[string]int{}
	for i, c := range cfg {
		rank[c] = i
	}
	return func(a, b string) bool {
		ra, oka := rank[a]
		rb, okb := rank[b]
		switch {
		case oka && okb:
			return ra < rb
		case oka != okb:
			return oka
		case (a == config.DefaultCategory) != (b == config.DefaultCategory):
			return b == config.DefaultCategory
		}
		return a < b
	}
}

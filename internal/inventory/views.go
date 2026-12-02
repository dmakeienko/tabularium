package inventory

import (
	"sort"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
)

// MatrixColumn is one cluster column.
type MatrixColumn struct {
	Name    string            `json:"name"`
	Title   string            `json:"title"`
	Labels  map[string]string `json:"labels"`
	Retired bool              `json:"retired"`
	Group   string            `json:"group"`
	Missing int               `json:"missing"`
}

// MatrixGroup is a run of adjacent columns with the same group label.
type MatrixGroup struct {
	Label string `json:"label"`
	Span  int    `json:"span"`
}

// MatrixCell is the intersection of a service and a cluster.
type MatrixCell struct {
	Cluster   string     `json:"cluster"`
	Expected  bool       `json:"expected"`
	Missing   bool       `json:"missing"`
	Retired   bool       `json:"retired"`
	Endpoints []Endpoint `json:"endpoints"`
	Removed   []Endpoint `json:"removed,omitempty"`
}

// MatrixRow is one service across all clusters.
type MatrixRow struct {
	Service       string       `json:"service"`
	Title         string       `json:"title"`
	Category      string       `json:"category"`
	Icon          string       `json:"icon,omitempty"`
	Cells         []MatrixCell `json:"cells"`
	CategoryStart bool         `json:"-"`
}

// Matrix is the services × clusters view.
type Matrix struct {
	GroupBy []string       `json:"group_by"`
	Groups  []MatrixGroup  `json:"groups"`
	Columns []MatrixColumn `json:"columns"`
	Rows    []MatrixRow    `json:"rows"`
	Missing int            `json:"missing"`
}

// CategoryGroup is a category with its endpoints.
type CategoryGroup struct {
	Category  string     `json:"category"`
	Endpoints []Endpoint `json:"endpoints"`
}

const retiredGroup = "retired"

func (m *Model) buildClusters(cfg *config.Config) {
	live := map[string]map[string]bool{} // cluster -> service -> present
	for _, e := range m.Endpoints {
		if e.Live() && e.Cluster != "" && e.Service != "" {
			if live[e.Cluster] == nil {
				live[e.Cluster] = map[string]bool{}
			}
			live[e.Cluster][e.Service] = true
		}
	}
	for _, c := range cfg.Clusters {
		out := Cluster{Name: c.Name, Title: c.Title, Labels: c.Labels, Aliases: c.Aliases, Retired: c.Retired,
			Expected: []string{}, Missing: []string{}}
		if out.Labels == nil {
			out.Labels = map[string]string{}
		}
		if !c.Retired {
			out.Expected = expectedFor(cfg, c)
		}
		for _, svc := range out.Expected {
			if live[c.Name][svc] {
				out.Present++
			} else {
				out.Missing = append(out.Missing, svc)
			}
		}
		out.Group = groupLabel(cfg.Matrix.GroupColumnsBy, c)
		m.Clusters = append(m.Clusters, out)
		m.MissingAll += len(out.Missing)
	}
	for i := range m.Clusters {
		m.clusterIdx[m.Clusters[i].Name] = &m.Clusters[i]
	}
}

func expectedFor(cfg *config.Config, c config.Cluster) []string {
	var list []string
	seen := map[string]bool{}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			list = append(list, k)
		}
	}
	for _, k := range cfg.Expected[c.Labels[cfg.ExpectedBy]] {
		add(k)
	}
	o := cfg.Overrides[c.Name]
	if o.Add == nil && o.Remove == nil {
		for name, ov := range cfg.Overrides { // override keys may be aliases
			if strings.EqualFold(name, c.Name) {
				o = ov
			}
		}
	}
	for _, k := range o.Add {
		add(k)
	}
	if len(o.Remove) > 0 {
		drop := map[string]bool{}
		for _, k := range o.Remove {
			drop[k] = true
		}
		kept := list[:0]
		for _, k := range list {
			if !drop[k] {
				kept = append(kept, k)
			}
		}
		list = kept
	}
	return list
}

func groupLabel(by []string, c config.Cluster) string {
	if c.Retired {
		return retiredGroup
	}
	var parts []string
	for _, l := range by {
		if v := c.Labels[l]; v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " · ")
}

func (m *Model) buildMatrix(cfg *config.Config) {
	mx := Matrix{GroupBy: cfg.Matrix.GroupColumnsBy, Groups: []MatrixGroup{}, Columns: []MatrixColumn{}, Rows: []MatrixRow{}}

	cols := make([]Cluster, len(m.Clusters))
	copy(cols, m.Clusters)
	sort.SliceStable(cols, func(i, j int) bool {
		a, b := cols[i], cols[j]
		if (a.Group == retiredGroup) != (b.Group == retiredGroup) {
			return b.Group == retiredGroup
		}
		if a.Group != b.Group {
			return a.Group < b.Group
		}
		return a.Title < b.Title
	})
	for _, c := range cols {
		mx.Columns = append(mx.Columns, MatrixColumn{Name: c.Name, Title: c.Title, Labels: c.Labels, Retired: c.Retired,
			Group: c.Group, Missing: len(c.Missing)})
		if n := len(mx.Groups); n > 0 && mx.Groups[n-1].Label == c.Group {
			mx.Groups[n-1].Span++
		} else {
			mx.Groups = append(mx.Groups, MatrixGroup{Label: c.Group, Span: 1})
		}
	}
	mx.Missing = m.MissingAll

	type key struct{ svc, cluster string }
	liveBy, removedBy := map[key][]Endpoint{}, map[key][]Endpoint{}
	rows := map[string]bool{}
	for _, e := range m.Endpoints {
		if e.Cluster == "" || e.Service == "" || e.Unassigned != "" {
			continue
		}
		k := key{e.Service, e.Cluster}
		if e.Live() {
			liveBy[k] = append(liveBy[k], e)
		} else {
			removedBy[k] = append(removedBy[k], e)
		}
		rows[e.Service] = true
	}
	expected := map[key]bool{}
	for _, c := range m.Clusters {
		for _, s := range c.Expected {
			expected[key{s, c.Name}] = true
			rows[s] = true
		}
	}

	var keys []string
	for k := range rows {
		keys = append(keys, k)
	}
	less := categoryOrder(cfg.Categories)
	sort.Slice(keys, func(i, j int) bool {
		a, b := m.serviceOf(keys[i]), m.serviceOf(keys[j])
		if a.Category != b.Category {
			return less(a.Category, b.Category)
		}
		if a.Title != b.Title {
			return a.Title < b.Title
		}
		return a.Key < b.Key
	})
	prevCat := "\x00"
	for _, k := range keys {
		svc := m.serviceOf(k)
		row := MatrixRow{Service: k, Title: svc.Title, Category: svc.Category, Icon: svc.Icon, CategoryStart: svc.Category != prevCat}
		prevCat = svc.Category
		for _, c := range mx.Columns {
			kk := key{k, c.Name}
			cell := MatrixCell{Cluster: c.Name, Retired: c.Retired, Expected: expected[kk], Endpoints: liveBy[kk], Removed: removedBy[kk]}
			if cell.Endpoints == nil {
				cell.Endpoints = []Endpoint{}
			}
			cell.Missing = cell.Expected && len(cell.Endpoints) == 0
			row.Cells = append(row.Cells, cell)
		}
		mx.Rows = append(mx.Rows, row)
	}
	m.Matrix = mx
}

func (m *Model) buildShared() {
	byCat := map[string][]Endpoint{}
	for _, e := range m.Endpoints {
		if e.Cluster == "" && e.Unassigned == "" {
			byCat[e.Category] = append(byCat[e.Category], e)
		}
	}
	var cats []string
	for c := range byCat {
		cats = append(cats, c)
	}
	sort.Slice(cats, func(i, j int) bool { return cats[i] < cats[j] })
	for _, c := range cats {
		list := byCat[c]
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].ServiceTitle != list[j].ServiceTitle {
				return list[i].ServiceTitle < list[j].ServiceTitle
			}
			return list[i].Host < list[j].Host
		})
		m.Shared = append(m.Shared, CategoryGroup{Category: c, Endpoints: list})
	}
}

// orderShared orders the shared view by the configured category order.
func (m *Model) orderShared(cfg []string) {
	less := categoryOrder(cfg)
	sort.SliceStable(m.Shared, func(i, j int) bool { return less(m.Shared[i].Category, m.Shared[j].Category) })
}

// Filter selects endpoints of the list view.
type Filter struct {
	Q          string
	Cluster    string // "-" selects endpoints without a cluster
	Service    string
	Category   string
	Source     string
	State      string
	Unassigned bool
}

// Select returns the endpoints that match f, in host order.
func (m *Model) Select(f Filter) []Endpoint {
	q := strings.ToLower(strings.TrimSpace(f.Q))
	out := []Endpoint{}
	for _, e := range m.Endpoints {
		switch {
		case f.Cluster == "-" && e.Cluster != "":
		case f.Cluster != "" && f.Cluster != "-" && e.Cluster != f.Cluster:
		case f.Service != "" && e.Service != f.Service:
		case f.Category != "" && e.Category != f.Category:
		case f.Source != "" && e.Source != f.Source:
		case f.State != "" && e.State != f.State:
		case f.Unassigned && e.Unassigned == "":
		case q != "" && !matches(e, q):
		default:
			out = append(out, e)
		}
	}
	return out
}

func matches(e Endpoint, q string) bool {
	for _, w := range strings.Fields(q) {
		if !strings.Contains(haystack(e), w) {
			return false
		}
	}
	return true
}

func haystack(e Endpoint) string {
	parts := []string{e.Host, e.URL, e.Service, e.ServiceTitle, e.Category, e.Cluster, e.ClusterRaw, e.HostedOn, e.Source}
	for k, v := range e.Labels {
		parts = append(parts, k, v)
	}
	return strings.ToLower(strings.Join(parts, " "))
}

// Options lists the distinct values for the filters of the list view.
type Options struct {
	Clusters   []string
	Services   []Service
	Categories []string
	Sources    []string
	States     []string
}

// FilterOptions returns the values the filter form offers.
func (m *Model) FilterOptions() Options {
	o := Options{States: []string{StateNew, StateActive, StateRemoved}}
	cl, ca, so := map[string]bool{}, map[string]bool{}, map[string]bool{}
	svc := map[string]bool{}
	for _, c := range m.Clusters {
		cl[c.Name] = true
	}
	for _, e := range m.Endpoints {
		ca[e.Category] = true
		so[e.Source] = true
		if e.Service != "" {
			svc[e.Service] = true
		}
	}
	o.Clusters = sortedKeys(cl)
	o.Categories = sortedKeys(ca)
	o.Sources = sortedKeys(so)
	for _, s := range m.Services {
		if svc[s.Key] {
			o.Services = append(o.Services, s)
		}
	}
	sort.Slice(o.Services, func(i, j int) bool { return o.Services[i].Title < o.Services[j].Title })
	return o
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ChangesWithin returns the changes of the last d.
func (m *Model) ChangesWithin(d time.Duration) []Change {
	if d <= 0 || d > m.retention {
		d = m.retention
	}
	out := []Change{}
	for _, c := range m.Changes {
		if m.Now.Sub(c.At) <= d {
			out = append(out, c)
		}
	}
	return out
}

// NewWindow is the duration an endpoint is shown as new.
func (m *Model) NewWindow() time.Duration { return m.newWindow }

// Retention is the duration the change log is kept.
func (m *Model) Retention() time.Duration { return m.retention }

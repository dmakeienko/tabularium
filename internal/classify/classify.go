// Package classify turns raw DNS records into endpoints by applying the
// configured rules and evidence checks.
package classify

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/source"
)

// Reasons why a candidate is unassigned.
const (
	UnknownCluster = "unknown-cluster"
	NoService      = "no-service"
)

// Ref points back to a record that produced an endpoint.
type Ref struct {
	Type   string   `json:"type"`
	Values []string `json:"values"`
}

// Candidate is an endpoint found in one source during one cycle.
type Candidate struct {
	Source     string
	Zone       string // empty for static endpoints
	Key        string // unique within the source: hostname, or URL for static
	Host       string
	URL        string
	Service    string
	Cluster    string // canonical declared cluster, or empty
	ClusterRaw string // cluster as written in the name, when it is not a declared cluster
	HostedOn   string // cluster found through owner or ingress IP evidence
	Labels     map[string]string
	Rule       string
	Unassigned string
	Created    time.Time // source creation time, zero if unknown
	Refs       []Ref
}

// SourceRecords are the records of one source.
type SourceRecords struct {
	Source  string
	Records []source.Record
}

type compiledRule struct {
	config.Rule
	re     *regexp.Regexp
	groups []string
}

type ipEntry struct {
	prefix  netip.Prefix
	cluster string
}

// Classifier applies one configuration.
type Classifier struct {
	cfg      *config.Config
	rules    []compiledRule
	clusters map[string]string // lower case name or alias -> canonical name
	owners   map[string]string // external-dns owner ID -> canonical cluster
	ips      []ipEntry
}

// New compiles the rules and indexes the clusters of cfg.
func New(cfg *config.Config) (*Classifier, error) {
	c := &Classifier{cfg: cfg, clusters: map[string]string{}, owners: map[string]string{}}
	for _, r := range cfg.Rules {
		re, err := regexp.Compile(r.Match)
		if err != nil {
			return nil, fmt.Errorf("rule %q: %w", r.Name, err)
		}
		c.rules = append(c.rules, compiledRule{Rule: r, re: re, groups: re.SubexpNames()})
	}
	for _, cl := range cfg.Clusters {
		c.clusters[strings.ToLower(cl.Name)] = cl.Name
		for _, a := range cl.Aliases {
			c.clusters[strings.ToLower(a)] = cl.Name
		}
		for _, o := range cl.DNSOwners {
			c.owners[o] = cl.Name
		}
		for _, s := range cl.IngressIPs {
			p, err := config.ParseIPOrPrefix(s)
			if err != nil {
				return nil, fmt.Errorf("cluster %q: %w", cl.Name, err)
			}
			c.ips = append(c.ips, ipEntry{prefix: p, cluster: cl.Name})
		}
	}
	return c, nil
}

// ResolveCluster maps a name or alias to the canonical cluster name.
func (c *Classifier) ResolveCluster(raw string) (string, bool) {
	n, ok := c.clusters[strings.ToLower(strings.TrimSpace(raw))]
	return n, ok
}

// Static turns the configured static entries into candidates.
func (c *Classifier) Static() []Candidate {
	src := c.cfg.StaticSource()
	out := make([]Candidate, 0, len(c.cfg.Static))
	for _, s := range c.cfg.Static {
		cand := Candidate{Source: src, Key: s.URL, URL: s.URL, Service: strings.ToLower(s.Service), Labels: map[string]string{}}
		for k, v := range s.Labels {
			cand.Labels[k] = v
		}
		if s.Category != "" {
			cand.Labels["category"] = s.Category
		}
		cand.Host = hostOf(s.URL)
		c.assignCluster(&cand, s.Cluster, "", false)
		out = append(out, cand)
	}
	return out
}

func hostOf(u string) string {
	s := u
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}

// assignCluster resolves the declared cluster and decides if the candidate is
// unassigned.
func (c *Classifier) assignCluster(cand *Candidate, raw, hostedOn string, fromEvidence bool) {
	cand.HostedOn = hostedOn
	switch {
	case raw != "":
		if name, ok := c.ResolveCluster(raw); ok {
			cand.Cluster = name
		} else {
			cand.ClusterRaw = raw
			cand.Unassigned = UnknownCluster
		}
	case fromEvidence && hostedOn != "":
		cand.Cluster = hostedOn
	}
	if cand.Unassigned == "" && cand.Service == "" {
		cand.Unassigned = NoService
	}
}

// nameInfo collects everything known about one hostname.
type nameInfo struct {
	addrs   []netip.Addr
	cnames  []string
	refs    []Ref
	created time.Time
	zone    string
}

type inventory struct {
	bySource   map[string]map[string]*nameInfo // source -> name -> info (address records only)
	all        map[string]*nameInfo            // name -> merged info across sources
	owner      map[string]string               // name -> external-dns owner ID
	ownerAlias map[string]string               // name (prefix stripped) -> owner ID
}

var ownerRe = regexp.MustCompile(`(?:^|,)external-dns/owner=([^,"]+)`)

// txtPrefixes are the record type prefixes of the new external-dns TXT format.
var txtPrefixes = []string{"cname-", "aaaa-", "a-"}

func buildInventory(in []SourceRecords) *inventory {
	inv := &inventory{
		bySource: map[string]map[string]*nameInfo{}, all: map[string]*nameInfo{},
		owner: map[string]string{}, ownerAlias: map[string]string{},
	}
	add := func(m map[string]*nameInfo, r source.Record) {
		ni := m[r.Name]
		if ni == nil {
			ni = &nameInfo{zone: r.Zone}
			m[r.Name] = ni
		}
		ni.refs = append(ni.refs, Ref{Type: r.Type, Values: append([]string(nil), r.Values...)})
		if !r.Created.IsZero() && (ni.created.IsZero() || r.Created.Before(ni.created)) {
			ni.created = r.Created
		}
		for _, v := range r.Values {
			switch r.Type {
			case source.TypeA, source.TypeAAAA:
				if a, err := netip.ParseAddr(v); err == nil {
					ni.addrs = append(ni.addrs, a.Unmap())
				}
			case source.TypeCNAME:
				ni.cnames = append(ni.cnames, strings.TrimSuffix(strings.ToLower(v), "."))
			}
		}
	}
	for _, sr := range in {
		m := inv.bySource[sr.Source]
		if m == nil {
			m = map[string]*nameInfo{}
			inv.bySource[sr.Source] = m
		}
		for _, r := range sr.Records {
			switch r.Type {
			case source.TypeA, source.TypeAAAA, source.TypeCNAME:
				add(m, r)
				add(inv.all, r)
			case source.TypeTXT:
				for _, v := range r.Values {
					id, ok := parseOwner(v)
					if !ok {
						continue
					}
					inv.owner[r.Name] = id
					label, rest, _ := strings.Cut(r.Name, ".")
					for _, p := range txtPrefixes {
						if strings.HasPrefix(label, p) {
							inv.ownerAlias[strings.TrimPrefix(label, p)+"."+rest] = id
							break
						}
					}
				}
			}
		}
	}
	return inv
}

// parseOwner extracts the owner ID of an external-dns TXT value.
func parseOwner(v string) (string, bool) {
	if !strings.Contains(v, "heritage=external-dns") {
		return "", false
	}
	m := ownerRe.FindStringSubmatch(v)
	if m == nil {
		return "", false
	}
	return m[1], true
}

func (inv *inventory) ownerOf(name string) (string, bool) {
	if id, ok := inv.owner[name]; ok {
		return id, true
	}
	id, ok := inv.ownerAlias[name]
	return id, ok
}

// resolveIPs follows CNAMEs inside the inventory and returns every address.
func (inv *inventory) resolveIPs(name string, depth int, seen map[string]bool) []netip.Addr {
	if depth > 8 || seen[name] {
		return nil
	}
	seen[name] = true
	ni := inv.all[name]
	if ni == nil {
		return nil
	}
	out := append([]netip.Addr(nil), ni.addrs...)
	for _, t := range ni.cnames {
		out = append(out, inv.resolveIPs(t, depth+1, seen)...)
	}
	return out
}

// evidence says which cluster, if any, ties a hostname to the clusters.
type evidence struct {
	ownerCluster   string
	ingressCluster string
}

func (c *Classifier) evidenceFor(inv *inventory, name string) evidence {
	var ev evidence
	if id, ok := inv.ownerOf(name); ok {
		ev.ownerCluster = c.owners[id]
	}
	if len(c.ips) > 0 {
		ips := inv.resolveIPs(name, 0, map[string]bool{})
		sort.Slice(ips, func(i, j int) bool { return ips[i].Less(ips[j]) })
		for _, ip := range ips {
			for _, e := range c.ips {
				if e.prefix.Contains(ip) {
					ev.ingressCluster = e.cluster
					break
				}
			}
			if ev.ingressCluster != "" {
				break
			}
		}
	}
	return ev
}

func (ev evidence) hostedOn() string {
	if ev.ownerCluster != "" {
		return ev.ownerCluster
	}
	return ev.ingressCluster
}

func (ev evidence) satisfies(require []string) bool {
	for _, r := range require {
		switch r {
		case config.RequireOwner:
			if ev.ownerCluster == "" {
				return false
			}
		case config.RequireIngressIP:
			if ev.ingressCluster == "" {
				return false
			}
		case config.RequireOwnerOrIngress:
			if ev.ownerCluster == "" && ev.ingressCluster == "" {
				return false
			}
		}
	}
	return true
}

// Classify applies the rules to the records of all sources. Records that
// match no rule are dropped. The result is sorted by source and key.
func (c *Classifier) Classify(in []SourceRecords) []Candidate {
	inv := buildInventory(in)
	var out []Candidate
	for src, names := range inv.bySource {
		for name, ni := range names {
			if cand, ok := c.classifyName(inv, src, name, ni); ok {
				out = append(out, cand)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (c *Classifier) classifyName(inv *inventory, src, name string, ni *nameInfo) (Candidate, bool) {
	ev := c.evidenceFor(inv, name)
	for _, r := range c.rules {
		m := r.re.FindStringSubmatch(name)
		if m == nil || !ev.satisfies(r.Require) {
			continue
		}
		if r.Action == config.ActionExclude {
			return Candidate{}, false
		}
		labels := map[string]string{}
		for k, v := range r.Labels {
			labels[k] = v
		}
		for i, g := range r.groups {
			if g != "" && i < len(m) && m[i] != "" {
				labels[g] = m[i]
			}
		}
		cand := Candidate{
			Source: src, Zone: ni.zone, Key: name, Host: name,
			URL:     r.Scheme + "://" + name,
			Service: strings.ToLower(labels["service"]),
			Rule:    r.Name, Created: ni.created, Refs: ni.refs, Labels: labels,
		}
		raw := labels["cluster"]
		delete(labels, "cluster")
		delete(labels, "service")
		c.assignCluster(&cand, raw, ev.hostedOn(), r.ClusterFromEvidence)
		return cand, true
	}
	return Candidate{}, false
}

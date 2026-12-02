package classify

import (
	"testing"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/source"
)

const cfgYAML = `
clusters:
  - name: prod-k8s-alpha
    aliases: [alpha]
    dns_owners: [prod-alpha]
  - name: prod-k8s-beta
    dns_owners: [prod-beta]
    ingress_ips: [192.0.2.0/28]
  - name: aws-prod
    aliases: [paas-prod]
rules:
  - name: noise
    match: '^(test|tmp)-'
    action: exclude
  - name: per-cluster
    match: '^(?P<cluster>[a-z0-9-]+-k8s-[a-z0-9]+|paas-prod)-(?P<service>[a-z0-9-]+)\.example\.com$'
  - name: global
    match: '^(?P<service>[a-z0-9-]+)\.example\.com$'
    require: [owner_or_ingress_ip]
  - name: nameless
    match: '^(?P<env>[a-z]+)\.lab\.example\.com$'
  - name: placed
    match: '^(?P<service>[a-z0-9-]+)\.placed\.example\.com$'
    require: [owner]
    cluster_from_evidence: true
    scheme: http
    labels: {category: Apps}
static:
  - {url: 'https://wiki.example.com/', service: wiki, category: Collaboration}
  - {url: 'https://argocd.aws.example.com', service: argocd, cluster: paas-prod}
  - {url: 'https://x.example.com', service: x, cluster: nope}
`

func newClassifier(t *testing.T) *Classifier {
	t.Helper()
	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func a(name, ip string) source.Record {
	return source.Record{Zone: "example.com", Name: name, Type: "A", Values: []string{ip}}
}
func cname(name, target string) source.Record {
	return source.Record{Zone: "example.com", Name: name, Type: "CNAME", Values: []string{target}}
}
func txt(name, owner string) source.Record {
	return source.Record{Zone: "example.com", Name: name, Type: "TXT",
		Values: []string{`"heritage=external-dns,external-dns/owner=` + owner + `,external-dns/resource=ingress/ns/x"`}}
}

func byKey(cs []Candidate) map[string]Candidate {
	m := map[string]Candidate{}
	for _, c := range cs {
		m[c.Key] = c
	}
	return m
}

func TestClassify(t *testing.T) {
	c := newClassifier(t)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recs := []source.Record{
		{Zone: "example.com", Name: "prod-k8s-alpha-argocd.example.com", Type: "A", Values: []string{"192.0.2.99"}, Created: created},
		a("alpha-k8s-gamma-argocd.example.com", "192.0.2.98"), // unknown cluster
		a("paas-prod-prometheus.example.com", "198.51.100.1"), // alias
		// global, owner via old TXT format
		a("grafana.example.com", "198.51.100.2"), txt("grafana.example.com", "prod-alpha"),
		// global, owner via new TXT format (type prefix)
		cname("keycloak.example.com", "lb.example.net"), txt("cname-keycloak.example.com", "prod-beta"),
		// global, evidence through ingress IP behind a CNAME chain
		cname("sonar.example.com", "edge.example.com"), cname("edge.example.com", "gw.example.com"), a("gw.example.com", "192.0.2.5"),
		// global without any evidence: dropped
		a("jira.example.com", "198.51.100.3"),
		// owner id that belongs to no cluster is no evidence
		a("stray.example.com", "198.51.100.4"), txt("stray.example.com", "someone-else"),
		// noise is excluded even when it matches another rule
		a("test-foo.example.com", "198.51.100.5"),
		// matched a rule but has no service
		a("prod.lab.example.com", "198.51.100.6"),
		// evidence placement
		a("tool.placed.example.com", "198.51.100.7"), txt("tool.placed.example.com", "prod-alpha"),
		// not an address record
		txt("lonely.example.com", "prod-alpha"),
	}
	got := byKey(c.Classify([]SourceRecords{{Source: "dns", Records: recs}}))

	check := func(key, cluster, service, hosted, unassigned string) Candidate {
		t.Helper()
		g, ok := got[key]
		if !ok {
			t.Fatalf("%s: missing; have %v", key, keys(got))
		}
		if g.Cluster != cluster || g.Service != service || g.HostedOn != hosted || g.Unassigned != unassigned {
			t.Errorf("%s: got cluster=%q service=%q hosted=%q unassigned=%q", key, g.Cluster, g.Service, g.HostedOn, g.Unassigned)
		}
		return g
	}
	g := check("prod-k8s-alpha-argocd.example.com", "prod-k8s-alpha", "argocd", "", "")
	if g.URL != "https://prod-k8s-alpha-argocd.example.com" || !g.Created.Equal(created) || g.Rule != "per-cluster" {
		t.Errorf("details: %+v", g)
	}
	g = check("alpha-k8s-gamma-argocd.example.com", "", "argocd", "", UnknownCluster)
	if g.ClusterRaw != "alpha-k8s-gamma" {
		t.Errorf("raw cluster: %q", g.ClusterRaw)
	}
	check("paas-prod-prometheus.example.com", "aws-prod", "prometheus", "", "")
	check("grafana.example.com", "", "grafana", "prod-k8s-alpha", "")
	check("keycloak.example.com", "", "keycloak", "prod-k8s-beta", "")
	check("sonar.example.com", "", "sonar", "prod-k8s-beta", "")
	check("prod.lab.example.com", "", "", "", NoService)
	g = check("tool.placed.example.com", "prod-k8s-alpha", "tool", "prod-k8s-alpha", "")
	if g.URL != "http://tool.placed.example.com" || g.Labels["category"] != "Apps" {
		t.Errorf("placed: %+v", g)
	}
	if g := got["prod.lab.example.com"]; g.Labels["env"] != "prod" {
		t.Errorf("free-form group label: %+v", g.Labels)
	}
	for _, k := range []string{"jira.example.com", "stray.example.com", "test-foo.example.com", "lonely.example.com"} {
		if _, ok := got[k]; ok {
			t.Errorf("%s must not be an endpoint", k)
		}
	}
}

func keys(m map[string]Candidate) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestRequireFailureFallsThrough(t *testing.T) {
	c := newClassifier(t)
	// "grafana" without evidence fails rule "global" and matches nothing else.
	got := c.Classify([]SourceRecords{{Source: "dns", Records: []source.Record{a("grafana.example.com", "198.51.100.2")}}})
	if len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestEvidenceAcrossSources(t *testing.T) {
	c := newClassifier(t)
	got := c.Classify([]SourceRecords{
		{Source: "one", Records: []source.Record{a("grafana.example.com", "198.51.100.2")}},
		{Source: "two", Records: []source.Record{txt("grafana.example.com", "prod-alpha")}},
	})
	if len(got) != 1 || got[0].Source != "one" || got[0].HostedOn != "prod-k8s-alpha" {
		t.Fatalf("%+v", got)
	}
}

func TestCNAMELoopTerminates(t *testing.T) {
	c := newClassifier(t)
	got := c.Classify([]SourceRecords{{Source: "dns", Records: []source.Record{
		cname("loop1.example.com", "loop2.example.com"), cname("loop2.example.com", "loop1.example.com"),
	}}})
	if len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestStatic(t *testing.T) {
	c := newClassifier(t)
	got := byKey(c.Static())
	w := got["https://wiki.example.com/"]
	if w.Source != "static" || w.Service != "wiki" || w.Cluster != "" || w.Labels["category"] != "Collaboration" || w.Host != "wiki.example.com" || w.Unassigned != "" {
		t.Errorf("wiki: %+v", w)
	}
	if g := got["https://argocd.aws.example.com"]; g.Cluster != "aws-prod" {
		t.Errorf("alias: %+v", g)
	}
	if g := got["https://x.example.com"]; g.Unassigned != UnknownCluster || g.ClusterRaw != "nope" {
		t.Errorf("unknown: %+v", g)
	}
}

func TestParseOwner(t *testing.T) {
	cases := map[string]string{
		`"heritage=external-dns,external-dns/owner=a-b,external-dns/resource=ingress/x/y"`: "a-b",
		`heritage=external-dns,external-dns/owner=zzz`:                                     "zzz",
	}
	for in, want := range cases {
		if got, ok := parseOwner(in); !ok || got != want {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	for _, in := range []string{"v=spf1 -all", "external-dns/owner=x", "heritage=external-dns"} {
		if _, ok := parseOwner(in); ok {
			t.Errorf("%q should not parse", in)
		}
	}
}

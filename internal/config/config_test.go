package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const minimal = `
clusters:
  - name: prod-k8s-alpha
    aliases: [alpha]
    dns_owners: [prod-alpha]
    ingress_ips: [192.0.2.10, 198.51.100.0/24]
rules:
  - name: all
    match: '^(?P<service>[a-z0-9-]+)\.example\.com$'
`

func TestParseDefaults(t *testing.T) {
	c, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.NewWindow.D() != 7*24*time.Hour || c.Retention.D() != 30*24*time.Hour {
		t.Errorf("windows: %v %v", c.NewWindow.D(), c.Retention.D())
	}
	if c.ExpectedBy != "type" || c.Server.Listen != ":8080" || c.Rules[0].Action != ActionInclude {
		t.Errorf("defaults not applied: %+v", c)
	}
	if c.Clusters[0].Title != "prod-k8s-alpha" {
		t.Errorf("title default: %q", c.Clusters[0].Title)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]string{
		"unknown field":      "clusterz: []\n",
		"empty":              "",
		"two documents":      minimal + "\n---\ntitle: x\n",
		"bad duration":       "new_window: soon\n",
		"bad regex":          "rules:\n  - {name: a, match: '('}\n",
		"bad ip":             "clusters:\n  - {name: a, ingress_ips: [nope]}\n",
		"dup alias":          "clusters:\n  - {name: a, aliases: [b]}\n  - {name: b}\n",
		"dup owner":          "clusters:\n  - {name: a, dns_owners: [x]}\n  - {name: b, dns_owners: [x]}\n",
		"plain ldap":         "sources:\n  - {name: ad, kind: activedirectory, ldap: {urls: ['ldap://dc.example.com'], bind_dn: cn=x, password_env: P}}\n",
		"two passwords":      "sources:\n  - {name: ad, kind: activedirectory, ldap: {urls: ['ldaps://dc.example.com'], bind_dn: cn=x, password_env: P, password_file: /p}}\n",
		"no password":        "sources:\n  - {name: ad, kind: activedirectory, ldap: {urls: ['ldaps://dc.example.com'], bind_dn: cn=x}}\n",
		"ad without ldap":    "sources:\n  - {name: ad, kind: activedirectory}\n",
		"two static":         "sources:\n  - {name: a, kind: static}\n  - {name: b, kind: static}\n",
		"unknown kind":       "sources:\n  - {name: a, kind: dns}\n",
		"bad require":        "rules:\n  - {name: a, match: x, require: [magic]}\n",
		"bad action":         "rules:\n  - {name: a, match: x, action: drop}\n",
		"static bad url":     "static:\n  - {url: 'ftp://x', service: a}\n",
		"static bad service": "static:\n  - {url: 'https://x.example.com', service: A b}\n",
		"override unknown":   "overrides:\n  nope: {remove: [a]}\n",
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(in)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"7d": 7 * 24 * time.Hour, "36h": 36 * time.Hour, "1.5d": 36 * time.Hour, "90s": 90 * time.Second,
	} {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("%s: got %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "d", "-1h", "5x"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("%q should fail", in)
		}
	}
}

func TestIPPrefix(t *testing.T) {
	p, err := ParseIPOrPrefix("192.0.2.10")
	if err != nil || p.String() != "192.0.2.10/32" {
		t.Fatalf("%v %v", p, err)
	}
	p, err = ParseIPOrPrefix("198.51.100.7/24")
	if err != nil || p.String() != "198.51.100.0/24" {
		t.Fatalf("%v %v", p, err)
	}
}

// The committed schema must match the structs.
func TestSchemaUpToDate(t *testing.T) {
	want, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join("..", "..", "schema", "config.schema.json"))
	if err != nil {
		t.Fatalf("read schema: %v (run `make schema`)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("schema/config.schema.json is out of date; run `make schema`")
	}
}

// Every example config must load.
func TestExamplesLoad(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "examples", "*.yaml"))
	if len(files) == 0 {
		t.Fatal("no example configs found")
	}
	for _, f := range files {
		if _, err := LoadFile(f); err != nil {
			t.Errorf("%s: %v", f, strings.TrimSpace(err.Error()))
		}
	}
}

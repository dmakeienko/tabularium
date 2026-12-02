package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	keyRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	groupRe   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validKind = []string{KindStatic, KindActiveDirectory}
)

// LoadFile reads, decodes, defaults and validates a configuration file.
func LoadFile(file string) (*Config, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes, defaults and validates configuration bytes. Unknown fields
// are rejected.
func Parse(b []byte) (*Config, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var c Config
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config is empty")
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("config must contain a single YAML document")
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Title == "" {
		c.Title = "Tabularium"
	}
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	if c.Storage.Path == "" {
		c.Storage.Path = "tabularium.db"
	}
	if c.Sync.Interval == 0 {
		c.Sync.Interval = Duration(5 * time.Minute)
	}
	if c.NewWindow == 0 {
		c.NewWindow = Duration(7 * 24 * time.Hour)
	}
	if c.RemovedWin == 0 {
		c.RemovedWin = Duration(7 * 24 * time.Hour)
	}
	if c.Retention == 0 {
		c.Retention = Duration(30 * 24 * time.Hour)
	}
	if c.ExpectedBy == "" {
		c.ExpectedBy = "type"
	}
	for i := range c.Clusters {
		if c.Clusters[i].Title == "" {
			c.Clusters[i].Title = c.Clusters[i].Name
		}
	}
	for i := range c.Services {
		s := &c.Services[i]
		if s.Title == "" {
			s.Title = s.Key
		}
		if s.Category == "" {
			s.Category = DefaultCategory
		}
	}
	for i := range c.Sources {
		s := &c.Sources[i]
		if s.Interval == 0 {
			s.Interval = c.Sync.Interval
		}
		if s.Kind == KindActiveDirectory {
			if len(s.Partitions) == 0 {
				s.Partitions = []string{"domain", "forest"}
			}
			if s.LDAP != nil {
				if s.LDAP.Timeout == 0 {
					s.LDAP.Timeout = Duration(30 * time.Second)
				}
				if s.LDAP.PageSize == 0 {
					s.LDAP.PageSize = 1000
				}
			}
		}
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.Action == "" {
			r.Action = ActionInclude
		}
		if r.Scheme == "" {
			r.Scheme = "https"
		}
	}
}

// Validate checks the configuration for mistakes. It collects every problem.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	// Clusters.
	names := map[string]string{}
	owners := map[string]string{}
	for i, cl := range c.Clusters {
		if cl.Name == "" {
			add("clusters[%d]: name is required", i)
			continue
		}
		for _, n := range append([]string{cl.Name}, cl.Aliases...) {
			k := strings.ToLower(n)
			if prev, dup := names[k]; dup {
				add("clusters[%d] %q: name or alias %q already used by cluster %q", i, cl.Name, n, prev)
			}
			names[k] = cl.Name
		}
		for _, o := range cl.DNSOwners {
			if prev, dup := owners[o]; dup {
				add("clusters[%d] %q: dns owner %q already used by cluster %q", i, cl.Name, o, prev)
			}
			owners[o] = cl.Name
		}
		for _, ip := range cl.IngressIPs {
			if _, err := ParseIPOrPrefix(ip); err != nil {
				add("clusters[%d] %q: ingress_ips: %v", i, cl.Name, err)
			}
		}
	}

	// Services.
	svc := map[string]bool{}
	for i, s := range c.Services {
		if !keyRe.MatchString(s.Key) {
			add("services[%d]: key %q must be lower case letters, digits, '.', '_' or '-'", i, s.Key)
		}
		if svc[s.Key] {
			add("services[%d]: duplicate key %q", i, s.Key)
		}
		svc[s.Key] = true
		if s.Path != "" && !strings.HasPrefix(s.Path, "/") {
			add("services[%d] %q: path must start with '/'", i, s.Key)
		}
		if strings.HasPrefix(s.Icon, "http://") {
			add("services[%d] %q: icon URLs must use https", i, s.Key)
		}
	}

	// Expectations.
	for label, list := range c.Expected {
		for _, k := range list {
			if !keyRe.MatchString(k) {
				add("expected[%q]: invalid service key %q", label, k)
			}
		}
	}
	for cl, o := range c.Overrides {
		if _, ok := names[strings.ToLower(cl)]; !ok {
			add("overrides: unknown cluster %q", cl)
		}
		for _, k := range append(slices.Clone(o.Add), o.Remove...) {
			if !keyRe.MatchString(k) {
				add("overrides[%q]: invalid service key %q", cl, k)
			}
		}
	}

	// Sources.
	srcNames := map[string]bool{}
	statics := 0
	for i, s := range c.Sources {
		if s.Name == "" {
			add("sources[%d]: name is required", i)
		} else if srcNames[s.Name] {
			add("sources[%d]: duplicate name %q", i, s.Name)
		}
		srcNames[s.Name] = true
		if !slices.Contains(validKind, s.Kind) {
			add("sources[%d] %q: kind must be one of %s", i, s.Name, strings.Join(validKind, ", "))
			continue
		}
		switch s.Kind {
		case KindStatic:
			statics++
			if s.LDAP != nil || len(s.ZonesInclude) > 0 || len(s.ZonesExclude) > 0 {
				add("sources[%d] %q: ldap and zone settings do not apply to kind static", i, s.Name)
			}
		case KindActiveDirectory:
			c.validateAD(i, s, add)
		}
	}
	if statics > 1 {
		add("sources: at most one source of kind static is allowed")
	}
	if len(c.Static) > 0 && statics == 0 && srcNames[StaticSourceName] {
		add("sources: the name %q is reserved for the implicit static source", StaticSourceName)
	}

	// Rules.
	ruleNames := map[string]bool{}
	for i, r := range c.Rules {
		if r.Name == "" {
			add("rules[%d]: name is required", i)
		} else if ruleNames[r.Name] {
			add("rules[%d]: duplicate name %q", i, r.Name)
		}
		ruleNames[r.Name] = true
		re, err := regexp.Compile(r.Match)
		if err != nil {
			add("rules[%d] %q: match: %v", i, r.Name, err)
		} else {
			for _, g := range re.SubexpNames() {
				if g != "" && !groupRe.MatchString(g) {
					add("rules[%d] %q: invalid group name %q", i, r.Name, g)
				}
			}
		}
		if r.Action != ActionInclude && r.Action != ActionExclude {
			add("rules[%d] %q: action must be include or exclude", i, r.Name)
		}
		if r.Scheme != "https" && r.Scheme != "http" {
			add("rules[%d] %q: scheme must be https or http", i, r.Name)
		}
		for _, q := range r.Require {
			if q != RequireOwner && q != RequireIngressIP && q != RequireOwnerOrIngress {
				add("rules[%d] %q: unknown require %q", i, r.Name, q)
			}
		}
	}

	// Static entries.
	seen := map[string]bool{}
	for i, s := range c.Static {
		u, err := url.Parse(s.URL)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			add("static[%d]: url %q must be an absolute http(s) URL", i, s.URL)
		case seen[s.URL]:
			add("static[%d]: duplicate url %q", i, s.URL)
		}
		seen[s.URL] = true
		if !keyRe.MatchString(s.Service) {
			add("static[%d] %q: service %q must be a lower case key", i, s.URL, s.Service)
		}
	}

	return errors.Join(errs...)
}

func (c *Config) validateAD(i int, s Source, add func(string, ...any)) {
	if s.LDAP == nil {
		add("sources[%d] %q: ldap is required for kind activedirectory", i, s.Name)
		return
	}
	l := s.LDAP
	if len(l.URLs) == 0 {
		add("sources[%d] %q: ldap.urls is required", i, s.Name)
	}
	for _, u := range l.URLs {
		pu, err := url.Parse(u)
		if err != nil || pu.Scheme != "ldaps" || pu.Hostname() == "" {
			add("sources[%d] %q: ldap url %q must be ldaps://host[:port]; plain LDAP is not supported", i, s.Name, u)
		}
	}
	if l.BindDN == "" {
		add("sources[%d] %q: ldap.bind_dn is required", i, s.Name)
	}
	if (l.PasswordFile == "") == (l.PasswordEnv == "") {
		add("sources[%d] %q: set exactly one of ldap.password_file and ldap.password_env", i, s.Name)
	}
	for _, p := range s.Partitions {
		if p != "domain" && p != "forest" && p != "legacy" {
			add("sources[%d] %q: unknown partition %q (use domain, forest or legacy)", i, s.Name, p)
		}
	}
	for _, g := range append(slices.Clone(s.ZonesInclude), s.ZonesExclude...) {
		if _, err := path.Match(g, ""); err != nil {
			add("sources[%d] %q: invalid zone glob %q", i, s.Name, g)
		}
	}
	if l.PageSize < 0 {
		add("sources[%d] %q: ldap.page_size must be positive", i, s.Name)
	}
}

// ParseIPOrPrefix parses an IP address or a CIDR into a prefix.
func ParseIPOrPrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an IP address or CIDR", s)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// Constants shared with other packages.
const (
	// StaticSourceName names the static source when none is declared.
	StaticSourceName = "static"
	// DefaultCategory is the category of services with none.
	DefaultCategory = "Other"
)

// StaticSource returns the name of the static source for this config.
func (c *Config) StaticSource() string {
	for _, s := range c.Sources {
		if s.Kind == KindStatic {
			return s.Name
		}
	}
	return StaticSourceName
}

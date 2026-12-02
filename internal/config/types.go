// Package config defines, loads and validates the Tabularium configuration.
//
// The structs below are the single source of truth: the strict YAML decoder,
// the validation rules and the published JSON Schema (schema/config.schema.json)
// all derive from them. Struct tags: `yaml` names the key, `desc` is the
// schema description, `enum` lists allowed values and `default` documents the
// default.
package config

// Config is the whole configuration file.
type Config struct {
	Title      string      `yaml:"title" desc:"Page title shown in the UI." default:"Tabularium"`
	Server     Server      `yaml:"server" desc:"HTTP server settings."`
	Storage    Storage     `yaml:"storage" desc:"Where the SQLite database lives."`
	Sync       Sync        `yaml:"sync" desc:"Default synchronisation settings."`
	NewWindow  Duration    `yaml:"new_window" desc:"How long an endpoint carries the new badge." default:"7d"`
	RemovedWin Duration    `yaml:"removed_window" desc:"How long a removed endpoint stays visible." default:"7d"`
	Retention  Duration    `yaml:"retention" desc:"How long the change log and removed endpoints are kept." default:"30d"`
	Clusters   []Cluster   `yaml:"clusters" desc:"Declared clusters; they become the columns of the matrix."`
	Services   []Service   `yaml:"services" desc:"Optional service catalog. Services that are not listed get a default entry."`
	Categories []string    `yaml:"categories" desc:"Display order of categories. Unlisted categories follow alphabetically."`
	Expected   Expected    `yaml:"expected" desc:"Services every cluster should have, keyed by the value of the label named in expected_by."`
	ExpectedBy string      `yaml:"expected_by" desc:"Cluster label whose value selects the expected list." default:"type"`
	Overrides  Overrides   `yaml:"overrides" desc:"Per-cluster changes to the expected list, keyed by cluster name."`
	Matrix     Matrix      `yaml:"matrix" desc:"Matrix view settings."`
	Sources    []Source    `yaml:"sources" desc:"Where endpoint candidates come from."`
	Rules      []Rule      `yaml:"rules" desc:"Ordered classification rules; the first match wins."`
	Static     []StaticRef `yaml:"static" desc:"Hand-written endpoints, always included. They belong to the static source."`
}

// Server holds HTTP settings.
type Server struct {
	Listen string `yaml:"listen" desc:"Address to listen on." default:":8080"`
}

// Storage holds database settings.
type Storage struct {
	Path string `yaml:"path" desc:"Path of the SQLite database file." default:"tabularium.db"`
}

// Sync holds default sync settings.
type Sync struct {
	Interval Duration `yaml:"interval" desc:"Default refresh interval of a source." default:"5m"`
}

// Cluster is a declared cluster.
type Cluster struct {
	Name       string            `yaml:"name" required:"true" desc:"Canonical cluster name."`
	Title      string            `yaml:"title" desc:"Short display name. Defaults to name."`
	Labels     map[string]string `yaml:"labels" desc:"Free-form labels such as type or env. They drive grouping and expectations."`
	Aliases    []string          `yaml:"aliases" desc:"Other names that identify this cluster in hostnames."`
	DNSOwners  []string          `yaml:"dns_owners" desc:"external-dns owner IDs (txtOwnerId) of this cluster."`
	IngressIPs []string          `yaml:"ingress_ips" desc:"Ingress or load-balancer IPs (or CIDRs) of this cluster."`
	Retired    bool              `yaml:"retired" desc:"Retired clusters expect no services and are greyed out."`
}

// Service is a catalog entry.
type Service struct {
	Key      string `yaml:"key" required:"true" desc:"Service key as captured by the rules, lower case."`
	Title    string `yaml:"title" desc:"Display name. Defaults to key."`
	Category string `yaml:"category" desc:"Category used for grouping." default:"Other"`
	Icon     string `yaml:"icon" desc:"A short text or emoji, or an https URL of an image."`
	Path     string `yaml:"path" desc:"Path appended to the endpoint URL, for example /login."`
}

// Expected maps a label value to the services expected for it.
type Expected map[string][]string

// Overrides maps a cluster name to changes of its expected list.
type Overrides map[string]Override

// Override adds or removes expected services for one cluster.
type Override struct {
	Add    []string `yaml:"add" desc:"Services to expect in addition."`
	Remove []string `yaml:"remove" desc:"Services not to expect."`
}

// Matrix holds matrix view settings.
type Matrix struct {
	GroupColumnsBy []string `yaml:"group_columns_by" desc:"Cluster labels whose values group the columns."`
}

// Source kinds.
const (
	KindStatic          = "static"
	KindActiveDirectory = "activedirectory"
)

// Source declares one endpoint source.
type Source struct {
	Name         string   `yaml:"name" required:"true" desc:"Unique source name."`
	Kind         string   `yaml:"kind" required:"true" enum:"static,activedirectory" desc:"Source type."`
	Interval     Duration `yaml:"interval" desc:"Refresh interval; defaults to sync.interval."`
	ZonesInclude []string `yaml:"zones_include" desc:"activedirectory: glob patterns of zones to read. Default: all zones."`
	ZonesExclude []string `yaml:"zones_exclude" desc:"activedirectory: glob patterns of zones to skip."`
	Partitions   []string `yaml:"partitions" desc:"activedirectory: DNS partitions to read: domain, forest, legacy. Default: domain and forest."`
	LDAP         *LDAP    `yaml:"ldap" desc:"activedirectory: connection settings."`
}

// LDAP holds the LDAPS connection settings of an activedirectory source.
type LDAP struct {
	URLs         []string `yaml:"urls" required:"true" desc:"ldaps:// URLs of domain controllers, tried in order."`
	BindDN       string   `yaml:"bind_dn" required:"true" desc:"DN of a read-only bind account."`
	PasswordFile string   `yaml:"password_file" desc:"File that holds the bind password."`
	PasswordEnv  string   `yaml:"password_env" desc:"Environment variable that holds the bind password."`
	CAFile       string   `yaml:"ca_file" desc:"Extra CA bundle (PEM) added to the system roots. Verification is always on."`
	ServerName   string   `yaml:"server_name" desc:"Override of the name used to verify the server certificate."`
	Timeout      Duration `yaml:"timeout" desc:"Timeout for connecting and for each search." default:"30s"`
	PageSize     int      `yaml:"page_size" desc:"Page size of searches." default:"1000"`
}

// Rule actions and evidence names.
const (
	ActionInclude = "include"
	ActionExclude = "exclude"

	RequireOwner          = "owner"
	RequireIngressIP      = "ingress_ip"
	RequireOwnerOrIngress = "owner_or_ingress_ip"
)

// Rule turns a record name into an endpoint, or drops it.
type Rule struct {
	Name                string            `yaml:"name" required:"true" desc:"Rule name, shown in the UI."`
	Match               string            `yaml:"match" required:"true" desc:"Regular expression (RE2) matched against the full hostname without trailing dot. Named groups become labels."`
	Action              string            `yaml:"action" enum:"include,exclude" default:"include" desc:"exclude drops matching records."`
	Require             []string          `yaml:"require" desc:"Evidence conditions that must all hold: owner, ingress_ip or owner_or_ingress_ip. A rule whose conditions fail does not match."`
	Labels              map[string]string `yaml:"labels" desc:"Fixed labels (including service, cluster, category) set by this rule. Named groups win over them."`
	Scheme              string            `yaml:"scheme" enum:"https,http" default:"https" desc:"URL scheme of generated endpoints."`
	ClusterFromEvidence bool              `yaml:"cluster_from_evidence" desc:"Without a cluster in the name, place the endpoint in the cluster found through owner or ingress IP evidence."`
}

// StaticRef is a hand-written endpoint of the static source.
type StaticRef struct {
	URL      string            `yaml:"url" required:"true" desc:"Full http(s) URL."`
	Service  string            `yaml:"service" required:"true" desc:"Service key."`
	Cluster  string            `yaml:"cluster" desc:"Declared cluster this endpoint belongs to; empty for shared services."`
	Category string            `yaml:"category" desc:"Overrides the catalog category."`
	Labels   map[string]string `yaml:"labels" desc:"Extra labels."`
}

# Tabularium design

Tabularium is a read-only inventory of service endpoints across many
Kubernetes clusters and beyond. It finds endpoints in authoritative DNS, uses
rules from config to sort them by cluster and service, and shows which
standard services each cluster has, which are missing, and what changed
recently.

It knows nothing about any organisation's naming. All meaning comes from
configuration.

## Goals

- **Discover endpoints by rule.** A new hostname that matches a rule shows up
  without any change to config.
- **Add anything else through config.** Services that are not discovered are
  listed in YAML, kept in git and reviewed like code.
- **One view across clusters.** A matrix of services × clusters that highlights
  expected services that are missing.
- **Small and safe to run.** One static binary, read-only access to sources,
  no write actions, no secrets about the endpoints themselves.

## Non-goals (for now)

Health checks and uptime, login and access control, editing through the UI,
reading Kubernetes APIs, and replacing a service catalog such as Backstage.
Each may come later; see *Roadmap*.

## Concepts

| Term | Meaning |
|---|---|
| **Source** | Where endpoint candidates come from (a DNS provider or static config) |
| **Record** | A raw item from a source: name, type, values, source timestamps |
| **Rule** | An ordered regex with named groups that turns a record into an endpoint, or drops it |
| **Endpoint** | A URL with labels: `cluster`, `service` and any other named groups or rule labels |
| **Cluster** | Declared in config: name, labels, aliases, ownership IDs, ingress IPs, retired flag |
| **Service** | A catalog entry: key, title, category, icon, optional path |

## Architecture

```text
sources ──► records ──► rules (classify / include / exclude) ──► endpoints ──► SQLite
 static                                                                         │
 activedirectory (LDAPS)                                       reconcile: first/last seen,
 route53 (v2)                                                  removed, change log
                                                                                ▼
                                             JSON API (read-only) ──► server-rendered UI (htmx)
```

- **Go** single binary, distroless image, `CGO_ENABLED=0` (pure-Go SQLite).
- Every source implements one interface: list records for its zones, with
  source timestamps when the source has them. Sources sync on their own
  schedule; a failing source keeps its last good data and reports an error.

## Sources

### `static`

Entries written in the top-level `static` list (`url`, `service`, optional
`cluster`, `category`, labels). They are always included and never marked new
or removed; deleting an entry from config deletes the endpoint. They belong to
the one source of kind `static`, or to an implicit source named `static`.

### `activedirectory` (v1)

- Reads AD-integrated DNS zones over **LDAPS only**, with a read-only bind
  account. Certificate verification is always on; an extra CA bundle is
  optional.
- Discovers the naming contexts from RootDSE (`domain`, `forest`, optionally
  legacy). Paged searches. Parses the `dnsRecord` binary format (MS-DNSP):
  A, AAAA, CNAME and TXT are used; the rest are ignored.
- Keeps `whenCreated` / `whenChanged`, and reads deletion tombstones so a
  removal has a real timestamp.
- `zones_include` / `zones_exclude` globs, matched against the zone name
  without the trailing dot (`*.example.com` does not match `example.com`
  itself). Default: all zones. `partitions` picks the DNS partitions to read:
  `domain` and `forest` (default) or `legacy`.
- Several domain controllers can be listed; they are tried in order and a
  zone that fails on one is retried on the next.
- A zone that cannot be read in full keeps its cached records and never
  triggers removals.

### `route53` (v2)

AWS default credential chain plus an optional `role_arn` per account. Public
and private hosted zones; alias targets are resolved as CNAME-like values.
Route 53 has no creation time, so `first_seen` is used.

## Classification

Rules are applied in order, and the first match wins.

```yaml
rules:
  - name: per-cluster
    match: '^(?P<cluster>[a-z0-9-]+-k8s-[a-z0-9]+)-(?P<service>[a-z0-9-]+)\.example\.com$'
  - name: global
    match: '^(?P<service>[a-z0-9-]+)\.example\.com$'
    require: [owner_or_ingress_ip]
  - name: noise
    match: '^(test|tmp)-'
    action: exclude
```

- Named groups become labels. `cluster` and `service` are special; any other
  group (`env`, `region`, …) is a free-form label. A rule can also set fixed
  `labels` (groups win over them) and a `scheme` (default `https`).
- A rule whose `require` conditions fail **does not match**: evaluation goes on
  with the next rule. Put `exclude` rules first, so that noise is dropped
  whether or not it has evidence.
- `require` adds evidence conditions, which must all hold:
  - `owner`: an **external-dns** TXT ownership record for the name exists, and
    its owner ID matches a cluster's `dns_owners`. Both the old and new TXT
    formats are understood.
  - `ingress_ip`: the A/CNAME target resolves, within the inventory, to an IP
    listed in a cluster's `ingress_ips`.
  - `owner_or_ingress_ip`: either one.
- **Cluster assignment:** an explicit `cluster` group (matched against names
  and aliases) places the endpoint in that cluster's column. Independently,
  the external-dns owner, then the ingress IP, tell which cluster the endpoint
  *runs on* (`hosted_on`). A global service therefore stays in *Shared
  services* with a "runs on" tag. A rule with `cluster_from_evidence: true`
  places endpoints without an explicit cluster in the `hosted_on` cluster
  instead.
- **Unassigned:** an endpoint whose `cluster` value matches no declared
  cluster, or a record that matched a rule but got no service. This is how new
  clusters and naming mistakes come to light. Records that match no rule are
  never stored or exposed.

## Clusters and expectations

```yaml
clusters:
  - name: prod-k8s-alpha
    labels: {type: platform, env: prod}
    aliases: [alpha]
    dns_owners: [prod-alpha]
    ingress_ips: [192.0.2.10]
  - name: old-k8s-beta
    retired: true

expected:                 # by the value of the label named in expected_by
  platform: [argocd, prometheus, logs]
  shared:   [argocd, prometheus]
expected_by: type         # default
overrides:
  prod-k8s-alpha: {remove: [logs]}
```

Retired clusters have no expected services and appear greyed out, after the
other columns. A cluster may also have a short `title` for the column header,
and `categories` sets the order in which service categories are listed.

## Lifecycle and storage

- SQLite, single writer (one replica). The schema is migrated automatically.
- Each endpoint stores `first_seen`, `last_seen`, `source_created_at`,
  `removed_at`, labels and its source references.
- **New:** `source_created_at` (or `first_seen` when the source has none)
  within `new_window` (default 7d). On the first import nothing is new unless
  the source timestamp says so.
- **Removed:** missing from two successful reads in a row, or a source
  tombstone. Removed endpoints stay visible during `removed_window` (default
  7d).
- The change log (added / removed / relabelled) is kept for `retention`
  (default 30d).

## Configuration

- One YAML file. Unknown fields are rejected. A JSON Schema is published with
  each release (`schema/config.schema.json`) for editors and CI checks.
- It is watched (polled every few seconds, so ConfigMap updates work) and
  reloaded without restart. An invalid config keeps the last good one; the
  error shows in the UI and as a metric. `server.listen` and `storage.path`
  only change after a restart. Sources whose settings did not change keep
  their cache and schedule.
- Secrets come only from files or environment variables (`*_file`, `*_env`),
  never inline.
- `tabularium -check-config <file>` validates a config offline;
  `tabularium -print-schema` prints the JSON Schema.

## UI and API

The pages are rendered on the server (Go `html/template` plus htmx), so
there is no Node toolchain. Every view is built on the read-only JSON API.

| View | Content |
|---|---|
| **Matrix** | Rows are services (ordered by category); columns are declared clusters, grouped by `matrix.group_columns_by`. Missing expected services are highlighted; retired clusters are greyed out. |
| **Shared services** | Endpoints with no cluster, grouped by category, with the hosting cluster as a tag when known |
| **List** | Search and filters (cluster, service, category, source, state), shareable URLs, CSV export |
| **Changes** | Endpoints added or removed within the window |
| **Unassigned** | Unknown clusters and unclassified matches |

API: `GET /api/v1/endpoints`, `/clusters`, `/services`, `/matrix`, `/changes`,
`/unassigned`, `/sources` (sync status). Operations: `/healthz`, `/readyz`,
`/metrics` (source sync status, counts, config reload errors).

There is no login and no endpoint that changes anything; deploy it on a
trusted network. Only records that matched a rule are exposed, never the raw
zone contents.

## Packaging and release

- GitHub Actions on every PR: golangci-lint, `go test -race`, govulncheck,
  Helm lint, schema check of the example configs.
- Releases: conventional commits and GoReleaser (semver). Images are
  multi-arch (amd64/arm64) on `ghcr.io/dmakeienko/tabularium`, signed with
  cosign (keyless) and shipped with an SBOM.
- Helm chart at `deploy/helm/tabularium`. Consumers can use the git tag as the
  chart source. Default security context: non-root, read-only root filesystem,
  all capabilities dropped, resources set.
- `make demo` runs with a static-only example config, with no external access.

## Roadmap

1. **v1:** `static` and `activedirectory` sources, rules, SQLite, the five
   views, JSON API, chart, release pipeline.
2. **v2:** `route53` source.
3. **Later:** HTTP health checks (status, latency, TLS expiry); blackbox
   exporter target export; a `kubernetes` source (HTTPRoute, Ingress,
   IngressRoute; namespace and owning app); an `axfr` source for non-AD DNS
   servers; Argo CD application status; optional OIDC login.

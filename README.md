# Tabularium

A small, read-only inventory of service endpoints across many Kubernetes
clusters and beyond. It discovers endpoints in authoritative DNS, sorts them by
cluster and service with rules from config, and shows which standard services
each cluster has, which are missing, and what changed recently.

It knows nothing about any organisation's naming: all meaning comes from one
YAML file. See [docs/DESIGN.md](docs/DESIGN.md) for concepts, rules and
lifecycle.

- **Discovers by rule.** A new hostname that matches a rule appears without a
  config change. Anything else is added as a `static` entry.
- **One matrix.** Services × clusters, with missing expected services
  highlighted, plus *Shared services*, *List* (search, filters, CSV),
  *Changes* and *Unassigned* views.
- **Small and safe.** One static binary, read-only access to its sources, no
  write actions, no login (run it on a trusted network).

## Try it

```sh
make demo        # static-only example, no external access
open http://localhost:8080
```

## Run it

```sh
tabularium -config /etc/tabularium/config.yaml
tabularium -check-config config.yaml   # validate offline (CI, pre-commit)
tabularium -print-schema               # JSON Schema of the config
```

Configuration starts from [`examples/`](examples/). Editors and CI can validate
against [`schema/config.schema.json`](schema/config.schema.json), which is
published with each release:

<!-- x-release-please-start-version -->
```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/dmakeienko/tabularium/v0.1.1/schema/config.schema.json
```
<!-- x-release-please-end -->

Secrets only come from files or environment variables (`password_file`,
`password_env`), never inline. The file is reloaded without a restart; an
invalid change is rejected, shown in the UI and counted in a metric.

### Kubernetes

```sh
helm install tabularium oci://ghcr.io/dmakeienko/charts/tabularium --version X.Y.Z -f my-values.yaml
```

Every release publishes the chart as a signed OCI artifact. From a checkout,
`deploy/helm/tabularium` is the same chart.

The chart runs **one replica** in a StatefulSet (SQLite has one writer) with a
ReadWriteOnce volume, as non-root with a read-only root filesystem. The config
goes in the `config` value and is mounted from a ConfigMap. Mount secrets with
`extraVolumes` / `extraVolumeMounts`. Pin the chart version and the image tag.

### Sources

| Kind | What it reads |
|---|---|
| `static` | Hand-written entries from the `static:` list |
| `activedirectory` | AD-integrated DNS zones over LDAPS (verification always on), with a read-only bind account |
| `route53` | planned for v2 |

A source that fails keeps its last good data. A zone that cannot be read in full
never causes removals; an endpoint counts as removed after two consecutive
successful reads without it, or on a deletion tombstone.

## API

Read-only JSON under `/api/v1`: `endpoints` (filters `q`, `cluster`, `service`,
`category`, `source`, `state`, `unassigned`; `format=csv`), `clusters`,
`services`, `matrix`, `changes?window=7d`, `unassigned`, `sources`.
Operations: `/healthz`, `/readyz`, `/metrics`.

## Develop

```sh
make test      # go test -race
make lint      # golangci-lint
make check     # what CI runs: tests, lint, schema, examples, Helm
make schema    # regenerate schema/config.schema.json after changing internal/config
```

The configuration structs in `internal/config` are the single source of truth
for parsing, validation and the JSON Schema; a test fails if the committed
schema is stale.

Pull requests are squash-merged and their **title** must be a
[Conventional Commit](https://www.conventionalcommits.org/) (`feat: …`,
`fix: …`; a check enforces it). release-please turns those into a release PR;
merging it tags the release, and GoReleaser publishes binaries and a multi-arch
image (`ghcr.io/dmakeienko/tabularium`), signed with cosign and shipped with an
SBOM. See [docs/release.md](docs/release.md) for the pipeline, how to verify a
release and the one-time repository setup.

## License

MIT

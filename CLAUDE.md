# Working on page

The product uses payday-generated messages and read service interfaces with
custom object-storage implementations. The S3 data plane runs independently
of GitHub and of the SQL scaffold. See README.md and docs/mvp.md.

## Boundaries

- `internal/storage`: streaming object contract and S3 adapter. Memory storage
  exists for tests. Logical keys never depend on POSIX operations.
- `internal/deploy`: versioned publication metadata, immutable snapshots,
  stable source ownership, durable control intents, publication history,
  previous-production asset leases and owned deletion helpers.
- `internal/routes`: pure pages.json parser, inventory validation and resolver.
  Publication, local route inspection and HTTP serving share this contract.
- `internal/githubsync`: discovery, fixed-SHA publication, Git ref selection,
  preview aliases, retention and GC. Policies belong to the source sync.
- `internal/metacache`: bounded read-only metadata L1/L2 with singleflight,
  mutable freshness revalidation and atomic disposable disk records. Freshness
  expiry does not delete entries. Keep source/writer reads outside this cache.
- `internal/serving`: hostname ownership plus bounded Site/compact-release/route
  metadata caches, shared by the base listener and the taken-hosts listener. Never retain complete file inventories or response bodies.
  Publication invalidates mutable metadata; leases expire on every request.
  It never downloads from a source or makes retention decisions.
- `internal/idtoken`: OpenID Connect ID token verification through go-oidc
  with its own key set (fetches bounded per issuer), discovery (or the issuer's
  configured `jwks` address, then no discovery) begun when serving starts, and a bounded cache of verified tokens. No policy;
  serving's access gate owns the rules.
- `internal/api`: directly implements generated Site/Deployment Get/List over
  the catalog. No SQL Sink, driver binding or generated mutation stack.
- `internal/app`, `cmd/page`: serving/sync, local route inspection, deployment
  control, status/config/version commands.
- `cmd/scaffold`, `cli`, `cmd/*.go`, `ts/src`: retained upstream SQL/React
  example; use examples/scaffold.yaml. The product does not import its wiring.

## Compatibility before v1.0.0

Before v1.0.0, support the current resource and storage formats. Do not add
fallback readers, migrations or API branches solely to preserve older formats.
Update examples, fixtures and deployment configuration with contract changes.
Check active production metadata when deploying a format change.

## Generate and verify

```sh
npm ci --prefix ts
go tool pd gen --ts .
go mod tidy
./scripts/check.sh
go test -race ./internal/api ./internal/app ./internal/deploy ./internal/githubsync ./internal/routes ./internal/serving ./internal/storage
./scripts/test-s3.sh
```

The S3 script starts the development S3 API when no endpoint is set. See the
README for endpoint overrides and remote Docker. S3 tests use isolated prefixes.
The live GitHub organization and live AWS are separate deployment checks.

Do not edit generated `*.pb.go`, `*.g.go`, `server/bare/`, `server/pd/`,
`internal/ent/`, `proto/app/payday/`, `proto/**/*_svc.g.proto`, or `ts/gen/`.
Edit source proto/overlays and regenerate. A schema change is complete only
when `go tool pd gen --check --ts .` passes.

payday is pinned to a release tag. Use `go tool pd upgrade --payday <tag>` for an
upgrade, then inspect regenerated files and run the checks.

## Lifecycle invariants

One active writer owns each source/site. Ownership uses a persistent source
configuration ID, not a process ID; origin metadata records the actual source.
Upload files before the completion manifest, then replace the small site
publication object. A failed pass keeps the last successful public state.
Source listing failures are not deletion signals.

External deployment commands only write operator intent to control.json. The
owning source applies that intent to site.json, serialized with its GC; use
ControlAppliedAt to distinguish saved intent from publication. Do not let an
external command publish a release between source validation and deletion.
Pinned/paused production still allows preview updates. Disabled intent is a
durable tombstone and must survive discovery and source outages.

Who may see a site is the production head's `access`, kept with its commit in
site.json `declared`; a release, pin, promotion or rollback never carries it, and
only the head's manifest is interpreted for it. Serving decides access after
loading the Site and before any release, preview or asset-lease lookup.

Names outside base_domain are the head's `hosts`, each kept with the moment a
sync first saw it declared (`since`, carried while declared, so an unchanged
head writes nothing). The first claim keeps a name (ties by site name);
deploy.PlanHosts decides, shared by serving and status, and never fails: a
clash, a name under base_domain or one `hosts.allow` refuses is a problem of
that site's name, never an index error. Taken hosts are production only and
served only by the `hosts.listen` listener; production is what the host was
indexed as, never a comparison with `<site>.<base_domain>`.

Validate pages.json before writing the completion manifest. Route settings
belong to the release. Previous-production asset leases expose only explicitly
immutable non-HTML files on the production host until expiry, checked on every
request. Preserve protected URL content across routing changes and rollback.
Leases protect GC; publication history alone does not.

Retire public references before GC. Check ownership and current references,
remove the completion manifest and then serving projection before deleting
content/sidecars, and keep the upload
marker until the end so interrupted GC is recoverable. A policy reselecting
an interrupted deletion must reupload a complete snapshot.

Branches/tags are source-specific moving aliases; commit snapshots are fixed.
The first-parent history policy is implemented only in Git sync. Add an OCI
source using its own selection policy when needed; do not invent a universal
reference parser or revision graph.

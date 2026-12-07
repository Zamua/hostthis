# celld

[celld](https://celld.dev) is a self-hosted runtime for Workers and Durable
Objects. hostthis keeps it as a **conformance check**, not as a supported deploy
target: the Worker is deployed to Cloudflare, and celld is a second
implementation of the platform that catches code relying on one provider's
behavior. The [browser-tab instance](../tab/README.md) also runs on it.

This page holds what is particular to celld. [SPEC.md](SPEC.md) describes the
product.

## Its config

`worker/wrangler.jsonc` is the deploy config. celld's is that file with
`worker/celld/settings.jsonc` over it, so the bindings and migrations are
written once and a setting celld cannot follow (the `compatibility_date`, say)
holds back celld alone. `worker/celld/project.mjs <dir>` writes a project celld
can run; the tab image builds its config the same way
(`tab/image/wrangler-tab.mjs`).

## The CI job

The `celld` job in `.github/workflows/ci.yml` runs a pinned celld node over a
MinIO bucket and points the adapter suites at it. The same suites run against
Miniflare on every `go test ./...`; this second run pins celld itself.

## Running it locally

With the celld version CI pins, from the repository root:

```sh
make bundle
node worker/celld/project.mjs worker/.celld/project
celld dev worker/.celld/project --port 8087
```

Rewrite the project after editing `worker/src`. Local durable state is kept
under the project's `.celld/`; stop celld before deleting it. On Linux the dev
watcher can see its own state writes and restart the application continuously,
so for anything automated run a node over an S3-compatible store instead:

```sh
celld deploy worker/.celld/project --bucket s3://<bucket> --endpoint <s3-endpoint>
celld --bucket s3://<bucket> --endpoint <s3-endpoint> --listen 127.0.0.1:8087
```

Then:

```sh
WORKER_TEST_ENDPOINT=http://127.0.0.1:8087 \
  go test -count=1 ./internal/storage -run 'TestConformance_Worker|TestWorkerBlobContract'
```

## What differs

- **One module.** celld loads one module plus the WASM modules beside it, so the
  Worker ships as one bundle. Every runtime runs that bundle.
- **Bound classes only.** celld registers only Durable Object classes that have
  a binding, so the retired `IntentLog` class keeps one (`INTENT_LOGS`). It
  also has no renamed-class migrations.
- **Concurrency.** celld may serve several events of one cell at once, so every
  check-and-mutate op runs under `blockConcurrencyWhile`.
- **Operator access.** Its internal `/do/<cell>` route addresses a cell by id
  and takes no further path, so a cell also reads the op from an `op` query
  (`/do/Paste:<id>?op=get`).
- **No cache.** Its Cache API always misses, so leave
  `HOSTTHIS_EDGE_CACHE_TTL_S` and `HOSTTHIS_BLOB_CACHE_MAX_BYTES` unset.

## Running a fleet

One fleet bucket serves one Worker application: a second `celld deploy` to the
same bucket replaces the first. Payloads live in that bucket under
`r2/payloads/`, beside celld's own state and lease writes, so **the bucket must
never carry a storage quota**: a full one would refuse those writes too and stop
the fleet, not just new uploads. celld holds an upload's bytes in memory while
it forwards them to the bucket; hostthisd's upload queue bounds that.

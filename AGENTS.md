# hostthis - contributor guide

Read this before doing substantive work on the project. It captures the
conventions we've agreed on and the workflow that keeps the repo coherent
over time. Read [`docs/SPEC.md`](docs/SPEC.md), the spec's index, next for what hostthis
actually does.

This project is public (open source). Don't put environment-specific notes, personal
identifiers, or operator-specific configuration here or anywhere else in
the tree - keep those in your local untracked config.

## Workflow

### Spec-first, always

Before any code change that adds or alters product behavior:

1. Open [`docs/SPEC.md`](docs/SPEC.md) and the file under `docs/spec/` that
   covers the area.
2. Confirm the spec already describes what you're about to build. If not,
   edit the spec first, re-read it, confirm it still hangs together as a
   whole.
3. Then write the code.

In a single commit, the spec should reflect the behavior the code in that
commit implements - not what existed before, not what we plan next. This
means the spec is never stale relative to code, by construction. The spec
is the source of truth for what the project does. The code is the
implementation.

Every other long-running project has watched its spec drift until nobody
trusted it. The discipline of editing the spec first is the only thing
that keeps the spec useful.

### Implementation discipline: DDD + TDD

Two non-negotiable practices when writing code.

**Domain-Driven Design.** Organize packages by *bounded context*, not by
technical layer.

- The domain layer (pure types, value objects, business rules) lives in
  its own package(s) and imports *nothing* from infrastructure - no
  SQL, no SSH, no HTTP, no third-party SDKs. It's plain Go data + pure
  functions you can test without spinning up anything.
- Infrastructure adapters (metadata repo, SSH server, HTTP handlers,
  object store) live in separate packages and depend on the
  domain. The domain never depends back.
- Application services orchestrate use cases by composing the domain
  with the adapters via small interfaces. Routes / SSH handlers /
  CLI verbs are thin translation layers that call services and shape
  the response.
- Don't reach for fancy DDD patterns (aggregates, events, unit-of-work,
  specifications) unless the type system or a concrete use case forces
  them. The shape - domain-pure, infra-separate, services-on-top - is
  what matters; the ceremony is optional.

**Test-Driven Development.** Tests are part of the same change as the
code they cover, not a follow-up.

- For new behavior: red → green → refactor. Write the failing test
  that pins the spec'd behavior, make it pass, clean up.
- For modifying existing behavior: write a characterization test that
  pins the *current* behavior first, then change the code + the test
  together. Keeps regressions visible.
- Prefer integration tests over unit tests where the boundary is real
  (a real metadata repo, a real SSH session via in-memory listener, etc.) - they catch
  more, mock less. Reserve unit tests for pure domain logic where
  there's nothing to integrate.
- A PR that "adds a feature without tests" doesn't ship. The spec edit
  + the code + the tests are one change.

### Commits

Conventional Commits style, single line. No co-author trailers, no
agent-attribution lines. Examples:

```
feat(ssh): accept anonymous uploads via 'none' auth method
fix(http): set Content-Disposition: attachment on unknown content types
docs(spec): clarify version pinning for keyed pastes
```

### Docs parity

`README.md`, `web/landing.html` (the apex page) and `web/llms.txt` (for
agents) describe the same service in three voices, so they carry the same
sections in the same order. A change to one section's content goes to all
three in the same commit. `TestDocsCarryTheSameSections`
(`cmd/hostthisd/pages_test.go`) fails when a heading is missing or extra in
any of them; an intentional difference goes in its allowlist with a reason.
The landing and llms.txt are templates (`{{APEX}}`, `{{SCHEME}}`,
`{{PASTE_URL}}`), so they read right for every deployment, path mode
included; the README names the public instance.

`docs/APPS.md` and `web/apps.html` (`/apps`) are a second pair for what a
hosted app can use, held to the same sections and the same rooms example.

## Engineering principles

Standing design rules for this codebase. They bind every change; a PR that
violates one either fixes its approach or changes the principle here first,
in the same spirit as spec-first. The list grows as decisions get made.

1. **No in-memory buffering of payloads.** The service is constant-memory by
   design: request and response bodies stream end to end, and resident memory
   must never track payload size. When a size must be known before storage
   accepts the bytes (a checksum, a length header), spill to a temp file -
   disk is the buffer, never the heap. A code path that reads a whole body
   into memory is a defect even when every current caller is small.

2. **No scans on the request path.** Prefix scans over churned key ranges
   cost object-store round trips that grow with an owner's LIFETIME activity,
   because replicated deletes leave markers scans must walk forever. Anything
   a user waits on reads point-gettable state: maintained documents and
   aggregates, updated transactionally at write time. Scans are for boot-time
   sweeps and offline reconciliation only.

3. **Fail open on unreadable data.** One undecodable record may cost accuracy
   (an under-count, a skipped row, a logged skip) but must never cost
   availability. Any path where a single damaged record can block reads,
   writes, or repair for a whole owner is a defect - the repair path
   especially must tolerate the very damage it exists to repair.

## Tests: assert the property, not the spelling

When an assertion compares a SERIALIZED form - JSON text, wire bytes, formatted
output - decode it and assert the value instead, unless the encoding itself is the
property under test (escaping of control characters, say). Two spellings can be
valid JSON for the same string (`"\uFFFD"` and a literal U+FFFD), so asserting the
spelling pins the Go toolchain, not the code, and such a test fails on a toolchain
upgrade while looking like an upstream bug.

## Repo layout

```
cmd/hostthisd/       single binary entry point
internal/
  domain/            pure types + invariants (no I/O)
  service/           use cases (upload, manage, deploy, owner rooms, admission)
  ssh/               SSH server (charm.land/ssh) + verb dispatch
  http/              apex landing page, agent notes, health endpoints
  worker/            metadata adapters over the Worker
  workertest/        runs the Worker locally for tests
  storage/           blob store layers, storage contract tests
  archive/           safe untar of site archives
  zstdenc/           the at-rest compression format
  mime/              content sniffing
  screen/            client of the pre-publish screening service
  cache/             CDN purge on write
  abuselog/          the abuse log record
  metrics/           Prometheus metrics
  drain/             graceful shutdown gate
  sitevalidation/    deploys built demo sites and reads them back from the Worker
worker/              the Worker: cells (Durable Objects), internal routes,
                     the public surface (pastes, sites, rooms); its own README
e2e/                 Playwright browser suite (Chromium + WebKit)
web/landing.html     apex landing page
web/apps.html        apex /apps page (docs/APPS.md is its Markdown twin)
web/shells/          render shells, their assets and shells.json; read by the
                     Worker build
web/vendored.json    each third-party file shipped: version, source, sha256 and
                     licence text (web/licenses); update it with the library
scripts/             smoke.sh (verb surface against a live host), repo checks
testdata/            vectors shared by the Go and Worker tests
docs/SPEC.md         spec index; with docs/spec/, the source of truth for behavior
docs/spec/           the spec, one file per area
docs/CELLD.md        the second runtime, a conformance check
docs/LANGUAGE.md     the nouns the product uses, and the ones it avoids
Dockerfile           multi-stage build; distroless static image
Makefile             build / check / test / run / smoke targets
AGENTS.md            contributor workflow conventions
README.md            user-facing manpage
```

## Local setup

Go 1.27+ (per `go.mod`), Node 24+ (`.nvmrc`; `make` and the Worker build refuse an older `node`), and Docker required.

The Go tests and `make run` run the Worker locally under Miniflare, from
`worker/localrt`. They run the bundle `worker/dist/index.js`, which esbuild builds
from the modules under `worker/src` and which is not committed. `make test`,
`make run` and `make e2e` build it and install the runtime on first use; a bare
`go test ./...` needs both done first, and the bundle rebuilt after every change
under `worker/src` or `web/shells` (the runtime refuses a stale one):

```
make bundle
npm ci --prefix worker/localrt
```

`internal/workertest` starts one runtime per test binary and hands each test its
own cell namespace (`workertest.Endpoint(t)`), so a test builds the production
adapters (`worker.NewPasteRepo`, `storage.NewWorkerBlobStore`, ...) against real
Worker code with no shared state.

```
make build         # local Go build → ./bin/hostthisd
make check         # what CI gates on: fmt-check, vet, fix-check, lint, typecheck, test, fuzz, vuln
make typecheck     # the Worker's JavaScript through its JSDoc (tsc, no output)
make test          # Go tests, the Worker tests, repo checks
make fuzz          # each Go fuzz target for FUZZTIME (default 30s)
make vuln          # govulncheck: fails on a reachable known vulnerability (also a CI job)
make run           # run locally, no container; ssh :2222, landing at :8080,
                   # path-mode reads from the Worker under Miniflare at
                   # localhost:8787 (state in ./data/worker)

make docker-build  # build the container image
make docker-up     # compose stack: ssh :12222, apex :18080, pastes :8787; data in ./data
make docker-smoke  # every ssh verb against it (CI runs both)
make docker-down   # tear down
```

### Storage: one domain, in the Worker

The domain lives once, in the Worker (`worker/src`): metadata in its
cells, payloads in its R2 binding, both reached at `HOSTTHIS_WORKER_ENDPOINT`
(see `docs/spec/metadata.md` "Metadata storage backends"). There is no Go copy of it to
keep in step. Production runs the Worker on Cloudflare; `make run`, the Go tests and
the browser suite run the same code under Miniflare.

The conformance suite pins the adapters' contract: it runs against the local
runtime on every `go test ./...`, and against a real celld node when
`WORKER_TEST_ENDPOINT` names one (the CI `celld` job, see
[`docs/CELLD.md`](docs/CELLD.md)), along with the blob contract.

Operator storage audits use the read-only, per-version manifest export under
`/operator/` (see `docs/spec/moderation.md`, "Per-version manifest export").
Preserve explicit missing/invalid manifest status: unreadable metadata must
never be reported as an empty set of object references.

### The public surface: the Worker

hostthisd serves no paste, site, shell or room. Its HTTP listener answers the
apex landing page, `/apps`, `/llms.txt` and `/AGENTS.md` beside it, and `/healthz` and
`/readyz`, and forwards the apex `/_solid/` paths to the Worker (the apex is
not behind the edge, so no Worker route reaches them); everything else is a
404. Every public read and the rooms API are
the Worker's, chosen by Host (`docs/spec/metadata.md` "The public surface"), and the
URLs hostthisd prints name the Worker's host.

Room invites are opt-in. The Paste cell serializes code assignment and
ticket redemption. Keep the default player path relay-only. Only a UUID
holder can issue a full room invite. Test both modes and reconnects under
Miniflare when changing admission.

The read surface is tested where it lives: `worker/test` (`npm --prefix worker
test`, part of `make test`), with the `*-live` suites under Miniflare. Go tests
that upload over SSH and read the result back (`internal/ssh`,
`internal/sitevalidation`) read from a Worker whose public surface is on, in
path mode at `localhost`: `workertest.PublicEndpoint(t)` hands each test its
own namespace of one shared runtime. `testdata/shells-golden.json` pins the
bytes and headers of every shell and asset; a change under `web/shells`
updates it in the same change.

Quick smoke from another terminal once `make run` is up:

```
echo '<!doctype html><h1>hi</h1>' | ssh -p 2222 -o StrictHostKeyChecking=no localhost
# → prints a URL like http://localhost:8787/p/abc12345
curl <that URL>
```

The binary defaults to `--mode path` (apex/p/&lt;slug&gt; URLs) for dev. Use
`--mode subdomain` only for production deploys with a wildcard cert.

### Browser e2e

The renderers are the product: a paste is served as a fixed HTML shell that
fetches the raw bytes and renders them client-side. A shell whose bundle 404s
or throws serves a blank page while every status code stays 200, so
`scripts/smoke.sh` cannot see it. The `e2e/` suite is what does.

It is a Playwright Test project, and every test runs in both Chromium and
WebKit: one test, every engine, so Safari's engine is covered without a second
suite.

```
make e2e        # run it (installs e2e/node_modules on first use)
make e2e-ci     # same, after installing the browsers and their system libraries
                # (PLAYWRIGHT_DEPS= skips the libraries, as CI's Playwright image has them)
make e2e E2E_FLAGS='tests/mermaid.spec.ts --project webkit'   # one file, one engine
```

Each Worker runs its public surface in path mode at `localhost`, a host its
daemon's internal endpoint (`127.0.0.1`) does not share, and the daemon prints
URLs on it, so the browser reads from the Worker while uploads go through
hostthisd.

The harness is `e2e/fixtures.ts`. A run builds `hostthisd` once and mints one
SSH key; each Playwright worker starts its own Worker under Miniflare and
its own daemon against it, on ephemeral ports, and tests upload over SSH the way
a user does. No staging, no network dependency. The `pageErrors` fixture
records uncaught exceptions, `console.error`, and failed or erroring
sub-resources, so a test that ends in `pageErrors.expectNone()` fails on a
blank page even when every response is a 200.

**A screenshot is evidence, not an assertion.** Every test asserts a semantic
DOM signal (an element, its text, a count, a state change) and attaches
screenshots through `shot(label)` for a human to review. Pixel diffing and
`toHaveScreenshot` are excluded on purpose: font rasterization differs between
a CI runner and a laptop, and that flake ends with the suite being ignored.

Every pull request keeps Playwright's HTML report as a build artifact. A PR
labelled `e2e-report` also publishes it to hostthis (one site per PR,
redeployed in place, deleted when the PR closes) and comments the link. Traces
are kept for failures only, which keeps each report small.

A test adds no product behavior, so the spec-first rule has nothing to bite on
here: extending this suite does not edit the spec.

## Deploy

This repo ships application code and a `make smoke` target only. Deploy
mechanics (image publishing, cluster manifests, rollout, log tailing,
takedown) live OUTSIDE this repo, in the operator's private
infra checkout. The shape is intentional: anyone cloning the public repo
gets a clean buildable + testable Go service with no operator paths,
ssh aliases, or sudo invocations baked in.

If you operate a deploy of hostthis, your operator-side concerns belong
next to your production deployment config (one directory per app),
and you reference this repo from there as a source dependency. The
operator-side Makefile shells through to `make -C <hostthis-repo> smoke`
for post-deploy verification.

The runtime config (apex domain, URL mode, scheme, storage backends) is
read from `HOSTTHIS_*` env vars, which
the operator's deployment supplies. The binary refuses to start without
`HOSTTHIS_APEX_DOMAIN` set.

## Don'ts

- Don't commit environment-specific paths, IPs, hostnames, account IDs,
  or operator credentials. The repo is meant to be a clean implementation
  that anyone can clone and run.
- Don't add personal preferences or session-specific notes here. Those
  belong in your local (untracked) config.
- Don't bypass the spec-first rule. If a fix is "too small to spec," it's
  either small enough that the spec was already correct, or it changes
  behavior and the spec needed updating. Either way: read the spec before
  the change.

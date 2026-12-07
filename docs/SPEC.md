# hostthis - spec

A self-hostable, dev-first paste service for content that *needs rendering
to be shareable* - HTML, Markdown, unified diffs, and a small future set
of rendered formats. Pipe a file to ssh, get back a URL. No signup, no UI,
no CLI to install. Your existing ssh key is the account.

```
$ cat index.html | ssh hostthis.dev
https://abc12345.hostthis.dev
```

This document defines the v1 surface. Anything not in it is intentionally
out of scope for v1 - see "Non-goals" at the bottom.

---

## What it is, what it isn't

- It IS: a hosting target for **content that needs rendering to share
  well** - HTML pages, Markdown docs, unified diffs - addressable by URL,
  with ssh-pipe as the primary upload mechanism.
- It IS: dev-first. The mental model is `git push` for documents - your ssh
  key is your identity, every operation is one line in a terminal.
- It IS NOT: a general file host. ZIPs, binaries, photos, videos belong
  elsewhere as uploads of their own. That bar is on what a single upload can
  be, not on what a site may carry: a site's files are its own, and a site
  that offers a download of its uploader's own app or installer (an APK,
  for instance, even one split into parts the page reassembles) is a site
  doing its job. No upload rule singles that out.
- It IS NOT: a comment/collaboration platform.
- It IS NOT: a transient blob host for opaque bytes.

## Where each part is

The spec is this file and the files under [`spec/`](spec/). A section named in
quotes ("Quarantine") is a heading in one of them.

| file | sections |
| --- | --- |
| [Formats and file handling](spec/formats.md) | Supported formats; File handling |
| [URLs and identity](spec/urls-identity.md) | URL shape; Identity |
| [SSH verbs and paste creation](spec/ssh.md) | Paste creation and status; Verbs (the `ssh hostthis.dev <verb>` surface) |
| [Static sites](spec/sites.md) | Static site archives |
| [Rooms, relay, WebRTC and push](spec/rooms.md) | Rooms (app persistence); Real-time room relay (WebSocket); WebRTC (peer-to-peer data, audio and video); Room push (scheduled Web Push) |
| [Limits and admission](spec/limits.md) | Limits |
| [Payload storage](spec/blobs.md) | Persistence; Blob storage backends |
| [Metadata storage](spec/metadata.md) | Metadata storage backends; Worker-backed metadata storage (production) |
| [The read surface](spec/reads.md) | Apex landing page; Edge caching; HTML sandboxing |
| [Moderation](spec/moderation.md) | Moderation controls |
| [Operations](spec/operations.md) | Health endpoints; Metrics; Self-hosting; Logs and events |

## Future directions (proposed, not built)

What remains proposed is an end-user AUTH model layered on top of Rooms
(see "Rooms (app persistence)" for the shipped, capability-only tier):
verifiable identity per app user, so an app can enforce "user A cannot
overwrite user B's record," which the Rooms tier deliberately does not.
The throughline holds: the metadata plane is the persistence layer, and
the differentiator is the SSH-native, no-account, your-key-is-your-identity
model. This revisits the "Comments / threaded discussion" non-goal:
hostthis would not build comments, but a USER could.

### End-user auth on rooms

- **Shape**: a per-app KV / document store. An app gets a namespace (a key
  prefix); its frontend hits `<app>.hostthis.dev/api/kv/<key>`
  (GET/PUT/DELETE), persisted in the metadata plane. A thin HTTP layer over the K-V. No
  server-side functions and no reactive subscriptions: running arbitrary
  user code is a sandboxing + security cliff, so this is NOT a FaaS.
  (The shipped Rooms tier is this shape with the room UUID as the access
  capability; the auth model below is what it gains next.)
- **The trust model (the thing that actually matters).** You cannot trust
  the client: any value the browser sends can be forged (edit the JS, or
  curl the API directly). Two DIFFERENT problems fall out, with different
  answers:
  - **Data integrity** ("is this score real?") is UNSOLVABLE client-side.
    No rule or auth fixes it; only re-running the app's logic on an
    authoritative server does, which is a full backend and out of scope.
    True of every client-side app: a hostthis-backed app either accepts it
    (fine for a casual leaderboard) or is not a fit.
  - **Access control** ("who may write WHOSE record?") IS solvable, and is
    the real job of the API's rules: user A cannot overwrite user B's
    record. The rules are about IDENTITY + OWNERSHIP, not value validation
    (a `score <= MAX` bound is a weak band-aid; `request.user ==
    resource.owner` is the load-bearing rule). This stops cross-user
    tampering even though it cannot stop A faking A's own value.
- **Identity** (two separate identities, do not conflate them):
  - **Creator** (who deploys) = the SSH key, as today. Optionally a linked
    account (e.g. Clerk) that groups a developer's many SSH keys into one
    identity with recovery; the SSH key stays the auth mechanism, the
    account is an opt-in management layer, the no-account path stays default.
  - **App end-user** (who plays / comments) is a per-app choice on a
    spectrum:
    1. NONE: anonymous + rate-limit (guestbook, public poll).
    2. CAPABILITY TOKEN: an unguessable per-record link; no accounts.
    3. BROWSER KEYPAIR: the user's browser generates a keypair (WebCrypto),
       the public key IS the identity, the app signs writes, hostthis
       verifies. Passwordless, accountless, no third party, no cost. No
       recovery / no cross-device without exporting the key (casual fit).
    4. REAL ACCOUNTS via JWT: the KV API is a JWT-VERIFYING resource server
       with a CONFIGURABLE issuer. The app sends the user's JWT; hostthis
       verifies it against the configured issuer's JWKS and keys the rules
       off the token claims (`sub` = user id). The issuer is either TURNKEY
       ("Sign in with hostthis", a hostthis-hosted issuer with Clerk under
       the hood: zero setup) or BYO (the developer points hostthis at their
       OWN issuer's JWKS: they own their users, pay their own auth, no
       lock-in). This is exactly how Supabase / Firebase / Hasura accept
       external auth: a JWT-verifying resource server.
  - The single hard commitment is the boring-correct foundation: the KV API
    verifies a JWT (or a keypair signature) and the rules read its claims.
    Same verification path for turnkey and BYO; the developer picks per app.
- **What it unlocks** (apps someone would actually ship): a self-hosted
  comments / guestbook widget (a Disqus replacement); a poll / voting app
  (a cell's event already does atomic counts); a high-score /
  save-state for browser games; a form backend ("Formspree over SSH"); URL
  shorteners, visitor counters, feature flags.
- **The product fork to decide first.** Offering "Sign in with hostthis"
  (the turnkey issuer) makes hostthis an identity provider + ECOSYSTEM: a
  shared user identity across all hostthis apps, a sticky network effect,
  but a walled garden hostthis pays for and that couples apps to it.
  Supporting only BYO keeps hostthis a HOST: apps are standalone, the
  developer owns their users. The configurable-issuer design lets hostthis
  ship the turnkey option AS the low-friction default without forcing the
  walled garden, because BYO is always the escape hatch. Leaning ecosystem
  vs host is a product call, bigger than the mechanism.

**Open design questions:** the rule model (identity + ownership
constraints evaluated server-side); the JWT-verifying resource-server
design, the turnkey-vs-BYO issuer config and the browser-keypair signature
path; and who pays for a turnkey "Sign in with hostthis" tier (the
ecosystem-vs-host product call).

---

## Non-goals (explicitly out of v1 scope)

These are interesting but expand the product beyond "host renderable
content." Keep the surface small.

- **Binary / non-renderable file hosting**. ZIPs, photos, videos,
  arbitrary blobs are out of scope.
- **Comments / threaded discussion**. Out of scope.
- **Password protection on public pastes**. Links are unlisted, not
  private; a password is out of scope.
- **View limits / view counts**. No view counts, public or private.
- **Visual editor**. ssh pipe is the only authoring tool. Edit locally,
  re-pipe.
- **Teams / orgs / shared accounts**. Personal use only.
- **Custom domains** (`pastes.mycompany.com`). The wildcard subdomain
  pattern covers branding-via-slug well enough.
- **Email notifications**. The ssh response IS the notification.
- **MCP server**. The apex landing page is already terse, factual, and
  curl-able by any LLM; it IS the programmatic reference. `/llms.txt` adds
  only the terms an agent must know before publishing (see "Notes for
  agents").
- **GitHub (or any third-party) account linking / OAuth**. ssh keys
  alone carry identity; we don't need a second source of trust.
- **Operator-configurable per-paste / per-identity caps**. Hardcoded
  product opinions; see "Self-hosting" for what is a knob.

If real demand surfaces for any of these later, they can be added
without breaking v1 semantics. These are explicit no's, not oversights.

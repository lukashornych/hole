---
title: Let apt fall over between user-listed Ubuntu mirrors through mirror+file, with the project's mirrors first
date: 2026-12-03
updated: 2026-12-03 12:00
status: accepted
kind: feature
issues: []
prs: []
areas: [assets/agents, assets/schema, internal/config, internal/image, internal/sandbox, internal/trust]
supersedes: []
superseded-by: []
relates: [2026-12-02-settings-resolve]
---

# Let apt fall over between user-listed Ubuntu mirrors through mirror+file, with the project's mirrors first

`container.aptMirrors` takes an ordered list of Ubuntu mirrors per architecture
(`{"amd64": [...], "arm64": [...]}`). The image build step `assets/agents/apt-mirrors.sh` picks the
list for the architecture it is built for, writes `/etc/apt/hole-mirrors.txt` with
`<url>\tpriority:<n>` lines and replaces every `URIs:` field of `ubuntu.sources` with
`mirror+file:/etc/apt/hole-mirrors.txt`, with `By-Hash: no` in the same stanzas. apt then uses
the first mirror and falls over to the next
on its own, for every later `apt-get` in the image and inside the running sandbox. The list is part
of the image identity, and the project's mirrors come before the global ones.

## Why

The build downloads every Ubuntu package from Canonical's servers. When they are slow or down, or a
nearer mirror is available, there was no way to point the build elsewhere, and a single replacement
mirror would only move the single point of failure.

## Options considered

### Fallback — apt's `mirror+file:` method (chosen) vs. a probe in Hole (declined)

- **Pros (chosen):** built into apt; falls over per file, so a mirror that dies in the middle of a
  build is handled too; no Hole code beyond writing two files.
- **Cons:** apt does not remember failures — every file and every `apt-get` starts again at
  priority 1, so a dead first mirror costs its timeout repeatedly.
- **Probe in Hole — rejected because:** it decides once at the start of the build and cannot react
  to a mirror that fails later; it is our code replacing a built-in feature. Revisit only if apt's
  per-file retries turn out to be unacceptably slow in practice.

### Architecture selection — in the Dockerfile (chosen) vs. in Go (declined)

- **Rejected because:** Hole does not know the daemon's architecture. `runtime.GOARCH` differs from
  it under a remote `DOCKER_HOST` or under Rosetta emulation. The build asks
  `dpkg --print-architecture`, and Hole passes both lists unchanged.
- One list without an architecture was declined too: a project shared between amd64 and arm64
  machines needs both (`ubuntu` vs `ubuntu-ports` archives). A per-item `arch` flag was declined
  as harder to read than two lists. apt's own `arch:` tag in the mirror file was not an option: it
  filters only `.deb` downloads, not `InRelease` or `Packages`.

### Identity — part of the image tag (chosen) vs. a runtime mount (declined)

- **Pros (chosen):** the same model as every other image-affecting setting; a project with its own
  list gets `agent-<project>` and the banner says `aptMirrors`.
- **Cons:** changing or reordering the list rebuilds the image from the mirror step on.
- **Runtime mount — rejected because:** the sources are used during the build, so a mount outside
  the identity would need a second mechanism for the build and would let a cached image disagree
  with the settings. The rebuild cost was accepted knowingly.

### Merge order — project first (chosen) vs. the generic array rule (declined)

- **Rejected because:** the generic rule concatenates lower precedence first, which would put the
  global mirrors in front of the project's, while the list order *is* the priority. Implemented as
  a named exception in `MergeWithProfile`, next to the `agents.<name>.args` one, so
  `hole settings resolve` shows the same order.

### By-hash — off in the rewritten stanzas (chosen) vs. apt's default (declined) vs. off globally (declined)

Found on the first real build with an unreachable first mirror. Ubuntu's `InRelease` carries
`Acquire-By-Hash: yes`; apt 2.8.4 then fetches `Packages` by hash, restarts at priority 1 for each
index, and after the first mirror's DNS failure or refused connection it never moves on — no
output, no exit (reproduced locally: killed by `timeout` after 60, 90 and 120 s; observed on the
host as a build stuck right after `Ign: … Packages`). A 503 from the first mirror does not trigger
it. With `By-Hash: no` the same scenario finished `update` in 7–8 s and `install -d` of 30
packages in another 7 s.

- **Cons (chosen):** by-hash protects against a mirror that is mid-sync; without it such a mirror
  gives a hash mismatch. Measured: on a mismatch apt marks the file `Ign` and fetches it from the
  next mirror, so the fallback covers that case too.
- **Default by-hash — rejected because:** the build hangs instead of falling over, which defeats
  the feature. The hang is gone in apt 3.0.4 (Debian trixie) and 3.3.7 (Debian testing), same
  repro: `update` finished in 28 s with by-hash and 7 s without, so even there by-hash only
  costs time. Revisit when the default base image moves past Ubuntu 24.04 (apt 2.8), or when
  Noble's apt gets a fix; no upstream report was found on 2026-12-03, and a report for Noble's
  apt was drafted for the developer to file.
- **`Acquire::By-Hash "no"` in `apt.conf.d` — rejected because:** it would also change
  `download.docker.com` and repositories added by setup hooks, which do not use the mirror list.
  The per-stanza field keeps the change inside the file Hole already rewrites. Neither touches
  `Acquire::Retries` or timeouts, so the decision to keep those at their defaults stands.

### Smaller decisions, each with its reason

| Decision | Rejected alternative and why |
|---|---|
| The list replaces `URIs` in every stanza, `noble-security` included | keeping security on Canonical's server: the user can add it to the list, and a forced extra host would defeat the purpose for users who cannot reach it |
| apt's retry and timeout defaults stay; no `apt.conf.d` snippet | tuning `Acquire::Retries` / `Acquire::http::Timeout` only helps a mirror that accepts connections and never answers |
| Hole adds no Canonical server as an implicit last resort | the user adds it at the end of the list when they want it |
| A project's list is gated by the trust prompt | the build downloads from addresses the repository chose, over the host's unfiltered network — the same class as `dependencies` |
| Mirror hosts are not added to the gateway allow-list | that would widen the sandbox's network because of a build setting; runtime `apt-get` needs `network.allow` |
| Only `http://` URLs (schema) | stock `ubuntu:24.04` has no CA certificates before the first `apt-get`, so an https mirror would fail silently in the first build step and work in later ones. Integrity comes from the archive signature. Can be relaxed later without a breaking change |
| No whitespace in a URL (schema) | the list travels as a space-separated build arg into a tab-separated file |
| No `user:pass@` in a URL (schema, added in review) | the URL is printed in the build log and the trust prompt and stored in the compose file; allowing it would put a credential in all three |

## Key technical details

- `internal/config/profiles.go` — `applyAptMirrors`: reverse application order (project overlays
  leaf first → project base → global overlays leaf first → global base), dedup by first
  occurrence, `[]` stays an array, an architecture no source names is not created.
- `internal/image` — `AptMirrorsAMD64`/`ARM64` in `Config` (nil normalizes to `[]`), differing key
  `aptMirrors`. A project that repeats the global list exactly stays on `agent-global`; a project
  that lists a subset in a different order does not, because the order differs.
- `assets/agents/Dockerfile` — the step sits **before** `CACHEBUST`, so `-r` does not redo it.
- `apt-mirrors.sh` — exits 0 when the list for the build's architecture is empty or the
  architecture is neither amd64 nor arm64; fails the build when a list is set but `ubuntu.sources`
  is missing (pre-24.04 base image) or has no `URIs` field. It uses only bash and `dpkg`, no
  `sed -i`, and stays bash-3.2 compatible because its unit test also runs on macOS hosts.
- **Looks like a bug, is not:** when every mirror fails, `apt-get update` exits 0 with `W:` lines
  and the build only fails at `apt-get install`. A mirror without `noble-security` therefore gives a
  green build without security updates; the README warns about it.
- **Looks like a bug, is not:** in local tests, two mirrors on the same IP with different ports and
  a refused connection on the first made apt skip the second. With different hosts the fallback
  works.

## Verification

Facts about apt, measured on Ubuntu 24.04.5 arm64, apt 2.8.4, with a local signed repository of 9
packages and two mirrors (`priority:1` broken, `priority:2` healthy), `apt-get update` +
`apt-get install -d`:

- `mirror+file:` works in deb822 `.sources`; URLs work with and without a trailing `/` and with a
  path.
- Without `priority:N` apt shuffled the mirrors (5 runs, different every time); with it, it picked
  the lowest number 5/5.
- Fallback works for 503/429/500 (~7 s per phase: 3 retries waiting 1+2+4 s, in parallel for all
  files), 403 and 404 (immediately), DNS failure (~7 s) and refused connection (~7 s).
- A mirror that accepts the connection and never answers: 60 s per file (2 × 30 s
  `Acquire::http::Timeout`), sequentially; with default retries an estimated ~4 min per file.
- Indexes come from the mirror that delivered `InRelease`; every file and every `apt-get` starts
  again from priority 1.

Tests:

- Unit: `TestAptMirrorsScript` (embedded script under bash with a stubbed `dpkg`, fixtures of both
  `ubuntu.sources` variants: empty list, other-architecture list, amd64, arm64, unknown
  architecture, missing sources with and without a list, case-insensitive field and continuation
  lines, a comment inside a continued field, glob characters with a file they would expand to, no
  `URIs` field, file modes `0644`), `TestCanonicalConfigCarriesAptMirrors`, `TestAptMirrorsPutHigherPrecedenceSourcesFirst`,
  `TestAptMirrorsMergedDocumentShape`, the `resolve_test.go` case, schema cases in
  `validate_test.go`, `TestTagChangesWithMirrorOrder`, `TestTagTreatsNilAndEmptyMirrorListsAlike`,
  `TestResolveNamesEveryDifferingKey/aptMirrors`, trust cases in `TestGrants` and `TestDigest`,
  golden `full.yml`.
- `make itest`: every package passed (`internal/sandbox` 1300 s), docker daemon reached over
  `DOCKER_HOST` from the agent sandbox. It ran before the review fixes, which touched only unit
  tests, the script's comment handling and the schema pattern.
- Manual, `./hole start claude . -r` on an arm64 macOS host with a public German mirror first and
  `ports.ubuntu.com` second: the step printed the arm64 list, apt fetched the mirror list
  (`Get:1 file:/etc/apt/hole-mirrors.txt Mirrorlist`) and then every index, `noble-security`
  included, from the first mirror. The gateway build in the same run still went to
  `ports.ubuntu.com`, as scoped.
- Manual, `-r` build on the same host with `http://nonexistent.invalid/ubuntu-ports/` first: before
  the by-hash change the build stopped after `Ign` of the `Packages` files from the first mirror;
  with `By-Hash: no` it fell over to the second mirror and finished.
- Repro of the hang, apt 2.8.4 arm64 in the agent sandbox: a local signed repository (4 suites ×
  4 components, 30 dummy packages, `Acquire-By-Hash: yes`, `by-hash/SHA256` copies) served on
  127.0.0.1, mirror list = unreachable host first, local repo second.

  | First mirror | by-hash | `apt-get update` | `install -d` (30 debs) |
  |---|---|---|---|
  | DNS failure | on | hung, killed after 60–120 s | — |
  | refused connection | on | hung, killed after 60 s | — |
  | 503 | on | 0 s, ok | 0 s, ok |
  | DNS failure | `By-Hash: no` | 8 s, ok | +7 s, ok |
  | refused connection | `By-Hash: no` | 7 s, ok | +7 s, ok |
  | hash mismatch (corrupted `Packages`) | `By-Hash: no` | ok, each index `Ign` then fetched from mirror 2 | — |

  The last two `By-Hash: no` rows used the script's own output, not a hand-written file. The
  refused-connection hang is not stable: in clean containers on docker 29.7.1 (apt 2.8.4 client,
  repository in a second container) a closed port on the *same* host as the working mirror did
  not hang, while a DNS failure hung again (killed after 60 s). The same containers with
  `python:3.13-slim` (apt 3.0.4) and `debian:testing` (apt 3.3.7) did not hang in any case.
- Manual, in the arm64 Ubuntu 24.04 agent sandbox: the script's output fed to the real
  `apt-get update` (sources redirected with `Dir::Etc::SourceParts`) was parsed and walked both
  mirrors in priority order; `update` exited 0 with `W:` lines.
- Both fixtures are byte-identical to `ubuntu.sources` of `ubuntu:24.04`
  (`sha256:168a88cc…c391`), arm64 and amd64 (`--platform linux/amd64` on a macOS host).
- The same image has no `/etc/ssl/certs/ca-certificates.crt`, which confirms the premise of the
  http-only rule.
- e2e was left to CI when this record was written.

An independent review (a second model, read-only) found no high-severity issue; its findings — a
missing `canonicalConfig` test, a comment line ending a continued `URIs` field, credentials in URLs,
README timing wording — were fixed before this record.

## Consequences & open follow-ups

- e2e runs in CI, not locally, for this change.
- Out of scope: the gateway image (shared, tagged only by the assets digest),
  `download.docker.com` and third-party repositories added by hooks.
- The first start after upgrading Hole rebuilds every image once: the embedded Dockerfile and the
  manifest shape changed.

## Related work

- [2026-12-02-settings-resolve](2026-12-02-settings-resolve.md) — `hole settings resolve` goes
  through `MergeWithProfile`, so it prints the project-first order without its own code.

## Timeline

- **2026-12-03** — implemented on `feat/apt-mirrors`.

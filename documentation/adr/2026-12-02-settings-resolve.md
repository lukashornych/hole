---
title: Print the merged settings for an agent and profile with `hole settings resolve`, checked by the code `hole start` uses
date: 2026-12-02
updated: 2026-12-03 18:00
status: accepted
kind: feature
issues: []
prs: []
areas: [internal/cli, internal/sandbox, internal/config]
supersedes: []
superseded-by: []
relates: [2026-12-03-apt-mirrors, 2026-12-03-claude-host-config-propagation]
---

# Print the merged settings for an agent and profile with `hole settings resolve`, checked by the code `hole start` uses

`hole settings resolve <agent>[:<profile>] <path>` prints, as JSON on stdout, the merged settings
document `hole start <agent>[:<profile>] <path>` would run with: global file (or
`HOLE_SETTINGS_FILE`), project file (or `HOLE_PROJECT_SETTINGS_FILE`), profile chain applied, values
unexpanded. It exits `1` with Hole's own message on stderr and nothing on stdout for every error
`start` reports at the settings and agent stage, and creates nothing.

## Why

Tools that wrap Hole (an IDE plugin, for example) need the effective settings of the sandbox they
are about to start — whether Docker-in-Docker is on, which libraries and network entries apply —
and want Hole's own validation errors before they open a terminal for `hole start`. Re-implementing
the merge (object deep-merge, array concat+dedup, the `agents.*.args` exception, the four-way
profile order, the override variables) in another language would drift from Hole with every
release. The constraint that shaped the design: the output becomes a public contract, and a
version of Hole without the command cannot be detected by its exit code.

## Options considered

### Output shape

#### Bare merged document (chosen)

`documents.merged` exactly as `Start` snapshots it, minus `profiles`.

- **Pros:** the caller reads the same keys the user writes; schema-valid keys Go does not model
  survive; the stability promise is simply "follows the settings schema".
- **Cons:** no metadata (which files contributed, which profiles exist, the enabled agent list).

#### Wrapper object with sources, profile names and enabled agents (declined)

- **Pros:** one call answers more questions.
- **Cons:** a second schema to keep stable; listing agents and profiles is a separate feature.
- **Rejected because:** the caller already chose the agent and profile; what it lacks is the final
  settings. Every extra field would be a promise made without a consumer. Revisit when a tool needs
  to *offer* profiles or agents.

#### Decoded `config.Settings` (declined)

- **Rejected because:** the struct drops schema-valid keys and adds zero values, so it is neither
  what the files say nor stable under refactoring of the Go type.

### Values

Unexpanded (chosen) vs. `$VAR` / `~` / relative paths expanded (declined). **Rejected because:**
expansion depends on the environment of the process that runs `start`, which is not the caller's;
an expanded value would be a guess presented as fact, and `internal/config` never expands anyway.

### Detecting support

Version gate (chosen) vs. a dedicated exit code (declined). **Rejected because:** Hole before this
command answers *invalid settings subcommand 'resolve'* with exit `1` and that cannot change, so
any exit code the new command chooses is still ambiguous on old versions. Callers gate on
`hole version`; every failure is plain exit `1`, like `start` and the other `settings` commands.

### How much of `Start` to run

#### Settings and agent stage (chosen)

`ValidateSettingsFile` → `loadSettingsDocument` → `config.Decode(merged)` → `resolveAgents`, the
latter extracted from `Start` so both run the same code.

- **Pros:** answers "which settings apply, and may this agent run with them" without git, the
  trust store or the container runtime; the error texts cannot drift.
- **Cons:** exit `0` does not mean `start` succeeds (trust prompt, settings-file exposure check,
  `network.ParseEntry` and subnet pool parsing, hooks, image build, runtime).

#### Settings only, agent unchecked (declined)

- **Rejected because:** whether the agent is enabled depends on the *merged*
  `container.enabledAgents`, which a profile can extend; settings for an agent `start` would refuse
  are meaningless to the caller.

#### The full pre-engine part of `Start` (declined)

Trust state, worktree derivation, `checkSettingsFileNotExposed`, `buildPolicy`.

- **Rejected because:** it makes the command depend on git, the trust store and `--library` input
  the caller does not pass, and turns "what settings apply" into "will start succeed". Revisit if a
  tool asks for the latter; it would be a separate mode, not a change of this output.

## Decision

**Chosen: the bare merged document, values unexpanded, a version gate, and the settings plus agent
stage of `Start`.** Together they give a caller exactly what it lacks — the final settings for the
agent and profile it already chose, and whether `start` would refuse that agent — while every merge
rule and error text stays in one code path with `start`, so nothing can drift. The narrower
contract (no metadata, no "will start succeed") is cheaper to keep stable than any wider one. A
tool that needs to *offer* profiles or agents, or to predict a full start, would justify a new mode
and a record that relates to this one; it would not change this output.

## Key technical details

- Entry points: `sandbox.ResolveSettings` and `resolveAgents` in `internal/sandbox/resolve.go`;
  `settingsResolve` in `internal/cli/settings.go`; `parseAgentSpec` in `internal/cli/cli.go`, shared
  with `runStart`.
- **Invariant:** a new settings- or agent-stage check added to `Start` before the engine must go
  through `ResolveSettings` (or `resolveAgents`), or `resolve` stops reporting what `start` rejects.
  `Start` still runs the trust gate and the exposure check *between* settings and agents; the order
  inside `Start` did not change.
- `applyAgentArgs` now starts from `[]any{}`: an `args: []` in a file used to become `nil` and
  marshal as `null`, which Hole's own schema rejects. The instance snapshot changes the same way,
  harmlessly.
- The encoder runs with `SetEscapeHTML(false)` and writes from a buffer only on success, so stdout
  is either the whole document or empty.
- Start-only options and `--` agent arguments are rejected in `settingsResolve` itself: `Parse`
  accepts every option for every command, and ignoring `--library` or `--with-docker` would suggest
  they shape the printed document. The other `settings` subcommands still ignore them silently.

## Verification

- Unit: `TestResolveSettings` (`internal/sandbox/resolve_test.go`) — merge rules, args concat, empty
  args, cross-file `extends`, unexpanded values, both override variables, every settings/agent
  error, agent enabled only by a profile, user agents, and a before/after walk of home and project
  proving nothing is created. `TestEmptyAgentArgsStayAnEmptyArray` (`internal/config`).
- CLI: `TestSettingsResolve*` (`internal/cli/settings_test.go`) — exact output with `&`/`<`/`>`,
  `{}` without files, `.` after `chdir`, the `:` guard in `Run`, every argument error with empty
  stdout, the override notice on the log and not stdout.
- `make lint`, `make test`, `make itest` green; manual `./hole settings resolve …` in this
  repository (Linux), including `HOLE_PROJECT_SETTINGS_FILE` and `| jq`.

## Consequences & open follow-ups

- The README promises the document follows the settings schema; a removed settings key must keep
  going through `CheckRemovedKeys`, which is what tools then see as an error.
- The README names 2.8.0 as the first version with the command, on the assumption that this `feat:`
  is the next minor release; correct it if the release number differs.
- `settings create|open|get` still accept and ignore start-only options; left as is (out of scope).

## Related work

- [2026-12-03-claude-host-config-propagation](2026-12-03-claude-host-config-propagation.md) — keeps every host-side problem a warning, so `ResolveSettings` needed no new check.

## Timeline

- **2026-12-02** — implemented on `feat/settings-resolve`.

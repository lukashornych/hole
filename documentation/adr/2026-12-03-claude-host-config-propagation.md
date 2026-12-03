---
title: Copy selected host MCP servers into the sandbox's ~/.claude.json merged at start by claude's own on-start.sh from a host-built patch, gated per feature
date: 2026-12-03
updated: 2026-12-03 18:00
status: accepted
kind: feature
issues: [74]
prs: []
areas: [internal/claudeconfig, internal/sandbox, internal/agents, internal/config, internal/trust, internal/network, internal/worktree, assets/agents, assets/schema]
supersedes: []
superseded-by: []
relates: [2026-11-12-command-bare-wrappers, 2026-12-02-settings-resolve]
---

# Copy selected host MCP servers into the sandbox's ~/.claude.json merged at start by claude's own on-start.sh from a host-built patch, gated per feature

`agents.claude.hostConfig.userMcpServers` and `localMcpServers` (each `true`, `false` or a list of
names) copy the MCP servers the user registered on the host with `claude mcp add` into the
sandbox's own `~/.claude.json` at every start. The host reads its file and writes a small patch
holding only the selected servers; claude's `on-start.sh` — a new optional, generic agent-plugin
script the entrypoint runs at every start — merges that patch into the baked file with a fixed `jq`
program before the prestart hooks run. The copy is one-way, the host
file is never written, and a project file needs the user's trust to ask for it.

## Why

User- and local-scope MCP servers live in `~/.claude.json`, which Hole deliberately does not share:
the sandbox gets a baked file with the onboarding flags, and only `~/.claude/` is commonly
mounted. Users had to re-register every server in every sandbox, or reach for a mount of the whole
file. The constraints that shaped the design:

- The servers must reach **every** `claude` process in the sandbox — the exec'd agent, a `-d`
  shell, prestart hooks, a `claude` started by another agent or tool — not just the one Hole execs.
- The baked file exists only inside the image (and a setup hook may have changed it), so the host
  cannot build the final file.
- `compose up` starts the agent process; by the time Hole regains control the agent may already
  have read the file. The only code that runs before the agent and before the prestart hooks is
  the entrypoint.
- The servers carry tokens (`env`, `headers`, URLs); nothing may log them, and a repository must
  not be able to pull them into a sandbox without a prompt.

## Options considered

### Patch built on the host, merged in the container by claude's `on-start.sh` (chosen)

Go selects the servers byte for byte into `<run>/agent-data/claude/patch.json` (`0700`/`0600`),
mounted read-only at `/tmp/hole-agent-data/claude` on the agent only; claude's `on-start.sh`
merges it into `${CLAUDE_CONFIG_DIR:-$HOME}/.claude.json`, reporting `warn:` / `error:` lines.

- **Pros:** every `claude` process reads the same file; local scope stays local scope; the merge
  runs before anything can read the file; the host does the selection, warnings and trust
  rendering in tested Go.
- **Cons:** the agent assets change, so every user's image rebuilds once after the upgrade (the
  embedded-assets digest is part of the tag); the outcome has to be checked after `up`, which costs
  one exec on every start whose image has claude enabled.

#### Where the container-side code lives

- **A merge block inside `entrypoint.sh`** — the first implementation. Rejected in review by the
  developer: it put Claude-specific code into the one script every agent shares.
- **`install-user.sh`, next to where the baked file is written** — rejected because it runs once at
  image build, while the selection is per run and per project, and the tokens would be baked into a
  cached, shared image.
- **A generic `on-start.sh` per agent plugin (chosen)** — optional for every agent, builtin and
  user alike. The image build installs it as `/opt/hole/agent-start/<agent>.sh`; the entrypoint
  runs the installed scripts with `HOLE_AGENT_DATA` (runtime data Hole mounted for that agent, if
  any) and `HOLE_AGENT_REPORT` (`warn:`/`error:` lines), before the prestart hooks. The entrypoint
  stays agent-agnostic, and the next agent that needs start-time setup has a place for it.

### Generated file plus `--mcp-config <file>` on the command (declined)

The alternative proposed in the issue.

- **Pros:** the baked file is never touched, the injected config is read-only and easy to inspect,
  and no entrypoint change means no image rebuild.
- **Cons:** the flag exists only on the process Hole execs.
- **Rejected because:** a `claude` from the `-d` shell, a prestart hook or another tool would not
  see the servers, and closing that gap needs a wrapper named `claude` on `PATH`, which collides
  with the native installer's `~/.local/bin/claude` (the reason Claude has no `command-bare.json`,
  see [2026-11-12-command-bare-wrappers](2026-11-12-command-bare-wrappers.md)). It also cannot
  express local scope as local scope. Revisit if Claude Code gains an environment variable that
  names extra MCP config files.

### A generic list of JSON keys or paths to copy (declined)

- **Pros:** one setting covers every future need.
- **Rejected because:** merge semantics would be decided by whatever the user typed — `projects`
  needs key *selection*, not a copy; a path such as `oauthAccount` would share credentials and
  state; and Hole could neither warn about commands and hosts nor render a meaningful trust
  prompt for an opaque path. Hence **features, not keys**: every later `hostConfig` property is a
  feature with its own selection, merge, warnings and trust rendering.

### Mounting `~/.claude.json` through `files.include` (declined)

- **Rejected because:** it shares the whole file both ways, Claude replaces the file by rename
  (which detaches a single-file bind mount), and the baked onboarding flags are lost.

### Building the complete `~/.claude.json` on the host (declined)

- **Rejected because:** the baked file exists only in the image, so the host would need a
  throwaway container per start (about 1–2 s, as measured for the agent version probe) and would
  still have to get the file in without a single-file mount.

### Merging with `Engine.Exec` after `compose up` (declined)

- **Rejected because:** the agent is already running then and may have read the file.

### Delivering the merge as a generated `000-…` prestart script (declined)

- **Pros:** no entrypoint change. A failing prestart script already ends the container, which
  matches the chosen fatal behaviour — that is not why it lost.
- **Rejected because:** it would appear as a user hook (a `prestart-000-…` log, `hasPrestart`
  forced on), sitting among the user's own hooks in the start-up log.

### Host-side notice for stdio servers instead of a probe (declined)

- **Pros:** cheapest; no exec.
- **Rejected because:** a notice cannot tell a command the image has from one it lacks, so it
  would warn about every stdio server on every start. A guessed list of "probably missing"
  commands was rejected for the same reason: what the image contains depends on `dependencies`
  and setup hooks, and one `command -v` exec gives the real answer.

## Decision

**Chosen: the host-built patch merged by claude's `on-start.sh`.** It is the only option that reaches every
`claude` process, keeps local scope, and finishes before the agent can read the file. The developer
decided the open points as follows:

1. **Enabled, not started.** The servers are copied whenever claude is in the image's enabled
   agents, whichever agent starts — so the tokens reach every sandbox of that configuration (the
   README says so).
2. **Trust-gated** from the project file (`agents.claude.hostConfig`, values `userMcpServers: all`
   / `userMcpServers: <name>` and the same for `localMcpServers`; frozen — they feed the digest;
   `false` renders nothing, so no recorded digest changed).
3. **`CLAUDE_CONFIG_DIR` on both sides.** The host file follows the host's variable; the sandbox
   target follows the variable set through `environment`. A target on a host mount is skipped (its
   servers are already there, and Hole never writes the host's Claude configuration). The baked
   file is **not** seeded into an in-container `CLAUDE_CONFIG_DIR`; Claude runs its onboarding
   there, as it already did.
4. **Names** follow Claude's own scope names.
5. **A merge failure in the container stops the start**: the user asked for servers the agent would
   otherwise run without. Every host-side problem stays warn-and-skip, so `sandbox.ResolveSettings`
   needs no new check ([2026-12-02-settings-resolve](2026-12-02-settings-resolve.md)).
6. **Worktrees share local-scope servers**, because Claude keys them by the main repository.
7. **stdio**: the real `command -v` probe in the container, warnings only. **http/sse**: a
   host-side hint with paste-ready `network.allow` entries; nothing is widened automatically.
8. **The asymmetric layer merge is accepted** (a project list narrows a global `true` but widens a
   global list); the generic merge rules stay, `false` is the off switch and the schema rejects `[]`.
9. **Host entry wins** a name clash, replacing the sandbox's entry whole (`+`, not `*`).

## Key technical details

- Entry points: `internal/claudeconfig` (pure: host file → patch + report),
  `internal/sandbox/claudeconfig.go` (`prepareClaudeHostConfig` before compose generation,
  `checkClaudeHostConfig` for the stdio probe), `internal/sandbox/agentstart.go` (`checkAgentStart`,
  after `verifyMasks` and before the phase is recorded as running), `assets/agents/claude/on-start.sh`
  (the merge), `assets/agents/entrypoint.sh` (the generic start-script loop), `Policy.AllowsEndpoint`
  (`internal/network/allow.go`; `Matches` ignores ports, literal IPs and host gateway zones, so it
  could not answer "will this connect"), `worktree.MainRepository` (shared with `Derive`).
- **Measured with Claude Code 2.1.335** and an isolated `CLAUDE_CONFIG_DIR`: user scope is
  top-level `mcpServers`; local scope is `projects["<key>"].mcpServers`, keyed by the **main
  repository root** inside git (also from a subdirectory and from a linked worktree) and by the
  symlink-resolved cwd outside git; a hand-written file with only the baked flags plus both
  sections is accepted by `claude mcp list`; Claude writes the file `0600`; with
  `CLAUDE_CONFIG_DIR` set the file is `$CLAUDE_CONFIG_DIR/.claude.json`. The keying is
  undocumented, so the host reads the main-repository key with the project directory as fallback,
  and the patch writes both keys (inside the sandbox Claude only computes the main repository when
  that repository is mounted).
- Looks like a bug, is not: the script gates on `-d` of the data directory, not `-f` of the patch
  (a `0700` directory under remapped ownership cannot be listed); it falls back to `sudo -n cat`
  for an unreadable patch; it compares the target directory's device with `/` (through symlinks)
  to detect a host mount; its `umask 077` is its own process's, so the agent does not inherit it.
- Invariant: the entrypoint contains no agent-specific code; it knows only the start-script
  contract (documentation/developer/agents.md, "Agent start scripts").
- Invariant: the patch format is closed — the `jq` program understands exactly
  `{"mcpServers":…, "projects":{"<key>":{"mcpServers":…}}}`. A new feature extends both sides.
- The patch stays in the run directory until teardown removes it, like the host's own file holding
  the same secrets.

## Verification

- An independent review (Fable) of the finished change found a guard bypass through a symlinked
  config directory (fixed: `stat -L`), a too-tight 2 s post-start wait, and hint inaccuracies for
  IPv6 literals and host gateway ports (fixed); all are covered by tests.
- Unit: schema accept/reject (`validate_test.go`), the five merge rows plus a profile
  (`merge_test.go`, `settings_test.go`), trust grants and digests (`trust_test.go`),
  `MainRepository` for main/linked/subdirectory/bare/non-repository (`worktree_test.go`),
  `AllowsEndpoint` (`allow_test.go`), selection, byte-for-byte copy, key fallback and a no-secrets
  assertion (`internal/claudeconfig`), planning, hint texts, include skip, file modes and the agent-
  only bind (`internal/sandbox/claudeconfig_test.go`, golden `testdata/claude-host-config.yml`),
  the embedded `entrypoint.sh` with the embedded claude `on-start.sh` installed, run against a
  temporary `HOME` (`claudeconfig_entrypoint_test.go`: merge, idempotence, `CLAUDE_CONFIG_DIR`,
  mounted and symlinked targets, failure modes, unreadable patch, the generic loop), the Dockerfile
  install loop (`agentstart_test.go`) and `OnStartScript` (`internal/agents`).
- Integration (`make itest`, docker 29 on a remote daemon, linux/arm64): the real entrypoint and
  claude `on-start.sh` as a
  non-root user in an alpine/bash image merges and renames on the container filesystem,
  `checkAgentStart` reads the outcome, the stdio probe finds a missing command, a failed merge is found in the log of
  the exited container, and a config directory on a tmpfs is reported `skipped:` with nothing
  written into it. The patch is copied into the image there, not bind-mounted, because the
  suite's daemon does not share the test machine's disk.
- Not yet run: `make e2e` and the manual host check on docker and podman, Linux and macOS
  (servers of both scopes visible with `claude mcp list`; linked worktree with `worktreeLinks`
  off and `ro`; the warnings; the host file byte-identical after the sandbox ran `claude mcp add`;
  the patch readable under rootless podman / Colima, directly or through the sudo fallback).

## Consequences & open follow-ups

- The `sudo -n cat` fallback is kept until the manual check on a runtime that remaps bind-mount
  ownership shows whether it is ever needed.
- MCP OAuth credentials are not copied (keychain on macOS, `~/.claude/.credentials.json` on Linux);
  an OAuth server may ask to sign in again, and its authorization host may need `network.allow`.
- Not done on purpose: Codex and Gemini (their MCP config lives in their config directories, which
  `files.include` already brings in), project scope (`.mcp.json` is in the mounted project),
  installing stdio commands or widening `network.allow`, rewriting `localhost` URLs.
- In a git submodule the derived local-scope key is `<superproject>/.git/modules`; only the
  project-directory fallback can match there. Left as is; Claude's own key in a submodule was not
  measured.
- The post-start check runs on every start whose image has claude enabled (claude ships an
  `on-start.sh`), one exec; it waits up to 10 s for the merge outcome (the plan said 2 s; a slow start
  sourcing `BASH_ENV` must not fail a healthy sandbox). It returns as soon as the outcome appears.
- If a Claude Code release changes the `projects` keying, local scope degrades to the fallback key
  and the info line `no local-scope MCP servers registered for <key>` names the key that was tried.

## Timeline

- **2026-12-03** — planned and implemented on `feat/claude-host-config` (issue #74); after review
  the merge moved from `entrypoint.sh` into claude's `on-start.sh`, a new generic plugin script.

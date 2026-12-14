# Hole

## What is Hole?

Hole is a CLI tool for running AI agents in isolated Docker sandboxes.

Running AI agents directly on your host machine is risky — they have access to your filesystem, network, and credentials. Built-in agent sandboxes (e.g. Claude Code's) can potentially be bypassed by the agent itself, since the agent controls the process.

Hole provides true isolation through:

- **Network control** — the sandbox has no route to the internet except through Hole's filtering gateway, which denies everything you have not allowed, on every protocol and port
- **File access control** — project files are mounted into the container, with configurable exclusions (e.g. `.env`, `node_modules`) hidden from the agent
- **Containerized execution** — the agent runs as a non-root user inside a Docker container that is destroyed on exit

> **Upgrading from 1.x?** Hole 2.0 is a single binary with no `jq`/`jv` dependency, and a few
> settings keys changed. See [MIGRATION.md](MIGRATION.md) — Hole also tells you exactly what to
> change the first time it reads an old settings file.

Table of contents:

- [What is Hole?](#what-is-hole)
- [Usage](#usage)
  - [Flags](#flags)
  - [Updating agents](#updating-agents)
  - [Passing arguments to the agent](#passing-arguments-to-the-agent)
  - [Other commands](#other-commands)
- [Installation](#installation)
  - [Supported Docker runtimes](#supported-docker-runtimes)
  - [Update](#update)
  - [Uninstall](#uninstall)
- [Agents](#agents)
  - [Claude Code](#claude-code)
  - [Gemini CLI](#gemini-cli)
  - [Codex CLI](#codex-cli)
  - [Custom agents](#custom-agents)
- [Configuration](#configuration)
  - [Project trust](#project-trust)
  - [File exclusions](#file-exclusions)
  - [File inclusions](#file-inclusions)
  - [Libraries](#libraries)
  - [Git worktrees](#git-worktrees)
  - [Network access](#network-access)
  - [Host gateway domains](#host-gateway-domains)
  - [Subnet pool](#subnet-pool)
  - [Dependencies](#dependencies)
  - [Container settings](#container-settings)
  - [Docker-in-Docker](#docker-in-docker)
  - [Environment variables](#environment-variables)
  - [Agent arguments](#agent-arguments)
  - [Hooks](#hooks)
  - [Profiles](#profiles)
  - [Configuration examples](#configuration-examples)
- [Logs](#logs)
- [Projects using Hole](#project-using-hole)

## Usage

Start a sandbox for a supported agent in a project directory:

```shell
hole start {agent} {project path}
```

for example:

```sh
hole start claude .
# or
hole start claude /path/to/project
```

The project path is required. Hole builds the sandbox image if needed, starts the gateway and the agent, and attaches your terminal to the agent CLI. When the agent exits, everything is destroyed.

Run without a terminal — from a script, a CI job, or with the output piped — and the agent gets no TTY and no open stdin, since there is no keyboard to forward. You still get its output and its exit code. An agent that waits for input sees end-of-input and exits instead of hanging, which also means `-d` opens a shell that closes immediately: to poke around a sandbox, run it from a terminal.

### Flags

| Flag | Description |
|---|---|
| `-d`, `--debug` | Open a bash shell instead of the agent CLI, for inspecting the sandbox |
| `-n`, `--dump-network-access` | After the agent exits, write the domains the sandbox resolved (and those it was refused) to `~/.hole/logs/{project}/network-access-{agent}-{id}.log` |
| `-r`, `--rebuild` | Force a rebuild of the sandbox images |
| `--update-agents` | Update the enabled agent CLIs inside the existing image before starting, without a full rebuild; see [updating agents](#updating-agents) |
| `--show-ignored-exclude-paths` | Warn about every [`files.exclude`](#file-exclusions) entry that matched nothing, one line each, instead of a single warning with their count |
| `-u`, `--unrestricted-network` | Disable egress filtering; allow all network access |
| `--with-docker` | Enable the Docker-in-Docker sidecar |
| `--trust-project` | Accept whatever the project's own settings ask for beyond the sandbox — host access and network widening alike — without being asked, and remember it; see [project trust](#project-trust) |
| `--library PATH[:MOUNT][:rw]` | Mount an extra directory (repeatable); mounted at its own host path unless `MOUNT` is given, read-only unless `:rw` |
| `--env KEY=VALUE` | Set a variable in the agent container for this start (repeatable), replacing the same key of [`environment`](#environment-variables); the value is literal and visible to `ps` on the host, so not for secrets |
| `--instance-id ID` | Use this instance ID instead of a random one: exactly 6 characters `a-z`, `0-9`. It must not belong to another running sandbox, in any project; a start that is rejected for that reason (or for a bad format) exits non-zero and creates nothing. Meant for tools that start Hole and then query it with [`hole list --json ID`](#machine-readable-list) |
| `--` | Everything after this is passed verbatim to the agent CLI |

`-r` is only needed to refresh *versions* (latest apt packages, latest agent CLIs). Changing a
setting that affects the image produces a new image automatically. For newer agent CLIs alone,
`--update-agents` is faster and does not re-run your setup hooks.

### Updating agents

Agent CLIs release often, and the sandbox image keeps the versions it was built with. Instead of a
full `-r` rebuild — which re-runs apt, every installer and all `hooks.setup` scripts — Hole can
update the agents inside the existing image:

```sh
hole start claude . --update-agents     # update all enabled agents in the image, then start
```

This runs each enabled agent's own update mechanism (`claude update`, `npm install -g …@latest`)
in a thin layer on top of the current image, checks that every agent still reports a version, and
only then switches the image over. If anything fails, the start continues with the old image and a
warning. An update that changes no version is discarded.

**Version check on start.** When the image already exists, Hole compares the installed agent
versions with the latest releases (fetched over HTTPS from the host — the npm registry and
Claude's download server — at most every 4 hours, with a 1-second limit so a slow network never
holds up a start) and asks:

```
Agent updates available: claude 2.1.282 → 2.1.296, codex 0.160.0 → 0.162.1
Update agents now? [Y/n/s = skip these versions]
```

- `Y` (or Enter) updates only the listed agents, then starts;
- `n` starts unchanged and asks again next time;
- `s` skips these versions: they are not offered again until an even newer release appears.

Without a terminal there is no prompt, only an info line naming `--update-agents`. Turn the check
off with [`container.agentUpdateCheck: false`](#container-settings). It is skipped with `-r` and
`--update-agents`, and on a start that builds the image anyway.

**Image growth.** Every update keeps the previous CLI in a lower image layer, so the image grows.
The start banner shows the history once there is one:

```
Agent image: hole-sandbox/agent-global:a28c47c6117e (shared) — 3 agent updates since clean build (1.92 GB → 2.81 GB, 1.46×)
```

Once the image reaches twice its clean size (or 40 updates), an update first offers a clean rebuild:

```
Agent image grew from 1.92 GB to 3.9 GB (2.0×) over 5 agent updates since the last clean build.
Rebuild cleanly now (also re-runs setup hooks)? [Y/n]
```

`Y` is the same as `-r`; `n` updates in place again. Without a terminal it warns and updates in
place. A clean rebuild — `-r`, or any settings change that produces a new image — resets the
history.

Things to know:

- Updates are not sticky across settings changes: a change that produces a new image tag builds it
  from the cache, with the CLI versions of the original build. Run `--update-agents` again.
- An update overrides a CLI version a setup hook pinned. Pin it in a custom agent instead, without
  an update script.
- The shared image is updated once for every project using it; a project-specific image is
  updated per project.
- With docker, the update needs a buildx builder using the `docker` driver (the default one) so
  the build can start from a local image; with another active builder the update is skipped with a
  warning naming it.

### Passing arguments to the agent

```sh
hole start claude . -- -p "explain this function"
hole start claude . --rebuild -- --output-format stream-json
```

Arguments after `--` reach the agent exactly as you typed them. `-d` cannot be combined with them, since debug mode replaces the agent command with a shell.

### Other commands

```sh
hole list                      # show running sandboxes
hole list r8tq2c               # show one sandbox by instance ID
hole list --json [ID]          # the same as JSON, for tools
hole list --json --no-gc ID    # JSON without cleaning up leftovers, for tools that poll
hole destroy                   # destroy ALL Hole Docker resources
hole destroy .                 # destroy resources for the current project
hole destroy /path/to/project  # destroy resources for a specific project
hole settings create project . # write .hole/settings.json with the $schema reference
hole settings create global    # the same for ~/.hole/settings.json
hole settings open project .   # edit the project settings file, then validate it
hole settings open global      # the same for the global settings file
hole settings get project .    # print the path of the project settings file
hole settings get global       # print the path of the global settings file
hole settings resolve claude . # print the merged settings as JSON, for tools
hole modify . network.allow add example.com   # allow a domain in the running sandbox
hole modify . network.allow    # edit the running sandbox's allow list interactively
hole version                   # print the installed version
hole update                    # upgrade to the latest release
hole uninstall                 # remove Hole's Docker resources and the binary
hole help                      # usage
```

`hole list` shows the instance ID, agent (and profile), project path, uptime, whether Docker-in-Docker is enabled, the sandbox network, how many entries [`hole modify`](#changing-the-network-of-a-running-sandbox) added to the running sandbox (`RUNTIME`), and which settings files were merged — the global one by path, e.g. `global(~/.hole/settings.json)+project`, so a sandbox started with [`HOLE_SETTINGS_FILE`](#alternative-global-settings-file) shows which file it runs with. A [`HOLE_PROJECT_SETTINGS_FILE`](#alternative-project-settings-file) override is named by path too, e.g. `project(/path/to/project-settings.json)`; the in-repo file stays plain `project`.

`hole list` also cleans up what dead sandboxes left behind, which costs a handful of container runtime calls. `--no-gc` skips that cleanup. The output stays correct: a dead sandbox is never listed, it is only not cleaned up by that call. Cleanup still happens on every `hole start` and every plain `hole list`.

With an instance ID, `hole list` shows only that sandbox; when it is not running, the table mode says so and JSON mode prints `[]`. A malformed ID is an error.

#### Machine-readable list

`hole list --json` prints a JSON array to stdout, one object per running sandbox, and nothing else: log lines (including cleanup messages) go to stderr. With nothing running, or an ID that is not running, it prints `[]` and exits `0`. An error — no container runtime, an unreadable registry — prints a message on stderr, nothing on stdout, and exits non-zero.

```json
[
  {
    "instanceId": "r8tq2c",
    "instanceName": "hole-sandbox-edeecms-1a2b3c4d-r8tq2c",
    "status": "running",
    "agent": "claude",
    "profile": "research",
    "projectPath": "/Users/me/projects/edeecms",
    "projectName": "edeecms-1a2b3c4d",
    "startedAt": "2026-10-21T10:14:03+02:00",
    "uptimeSeconds": 754,
    "docker": false,
    "networks": ["hole-sandbox-edeecms-1a2b3c4d-r8tq2c_sandbox", "hole-sandbox-edeecms-1a2b3c4d-r8tq2c_internet"],
    "settings": ["global(~/.hole/settings.json)", "project"],
    "settingsFiles": ["/Users/me/.hole/settings.json", "/Users/me/projects/edeecms/.hole/settings.json"],
    "flags": {
      "debug": false,
      "rebuild": false,
      "unrestricted": false,
      "dumpNetworkAccess": false,
      "withDocker": false
    },
    "pid": 48211,
    "version": "2.3.0"
  }
]
```

| Field | Meaning |
|---|---|
| `instanceId`, `instanceName` | The 6-character ID, and the name Docker resources are prefixed with |
| `status` | `starting`, `running` or `stopping`, see below |
| `agent`, `profile` | The agent, and the profile (`""` when none — never omitted) |
| `projectPath`, `projectName` | The project directory, and the name Hole derives from it |
| `startedAt`, `uptimeSeconds` | Start time (RFC 3339 with offset), and seconds since then |
| `docker` | Docker-in-Docker is enabled. It is set once the sidecar's volume exists, so it can read `false` while `starting` and turn `true` later |
| `networks` | The sandbox's networks, `[]` when none exist yet — never `null` |
| `settings` | The labels of the merged settings files, as in the table's SETTINGS column; `["defaults"]` when no file contributed |
| `settingsFiles` | Absolute paths of the merged settings files, `[]` when none |
| `flags` | The flags the sandbox was started with |
| `pid` | PID of the `hole start` process — the one to signal to stop the sandbox |
| `version` | The Hole version that started the sandbox |
| `runtimeEntryCount` | How many `network.allow` and `network.hostGatewayDomains` entries [`hole modify`](#changing-the-network-of-a-running-sandbox) added to the running sandbox; `0` when none |

Fields are stable: new ones may be added, existing ones are never renamed or removed.

`status` is `starting` from the moment the sandbox is registered until the agent container is up, then `running`. It becomes `stopping` when `hole start` receives SIGINT, SIGTERM or SIGHUP, or when teardown begins for any other reason (the agent exited, the watchdog or a cleanup took over); a sandbox that is torn down drops out of the list. A sandbox started by a Hole version without this field reports `running`. `status` is defined only by `hole list --json`: the files under `~/.hole/instances/` are not a contract and never contain `stopping`.

Tools that poll should use `--no-gc`, so a poll every second does not keep the container runtime busy with cleanup.

#### Machine-readable settings

`hole settings resolve <agent>[:<profile>] <path>` prints the settings `hole start <agent>[:<profile>] <path>` would run with — the global file (or [`HOLE_SETTINGS_FILE`](#alternative-global-settings-file)) and the project file (or [`HOLE_PROJECT_SETTINGS_FILE`](#alternative-project-settings-file)) merged, with the [profile](#profiles) chain applied, by the same rules and the same code as `hole start` — as one indented JSON document on stdout, and nothing else. Both arguments are required; use `.` for the current directory.

```sh
hole settings resolve claude:research /path/to/project
```

```json
{
  "container": {
    "enabledAgents": [
      "claude",
      "codex"
    ]
  },
  "environment": {
    "API_TOKEN": "$API_TOKEN"
  },
  "network": {
    "allow": [
      "registry.example.com:443"
    ]
  }
}
```

- **Values exactly as written** in the files: `$VAR` and `~` are not expanded and relative paths are not resolved. Keys are sorted; arrays keep the merge order.
- **Only what the files say.** Defaults are not filled in; with no settings file at all it prints `{}`. `profiles` is not printed (the selected profile is already applied); a `$schema` key is kept when a file has it.
- **Literal secrets are printed.** `environment` and agent `args` hold whatever the files hold, so never log the output. A validation error on stderr can quote the offending value too (a schema pattern mismatch names it), exactly as `hole start` does.
- **Exit `0`** with the document on stdout. Log lines — for example the notice that `HOLE_PROJECT_SETTINGS_FILE` replaces the in-repo file — go to stderr, even on success.
- **Exit `1`**, a message on stderr and **nothing on stdout** for everything `hole start` would reject at this stage: a missing or relative `HOLE_SETTINGS_FILE` / `HOLE_PROJECT_SETTINGS_FILE`, invalid JSON, a schema violation or a removed key, an unknown profile or an `extends` cycle, an invalid or unknown agent, an agent that is not in `container.enabledAgents` once the profile is applied, an unknown name in `container.enabledAgents`, a custom agent directory with an invalid name or one that collides with a built-in agent, an enabled custom agent with an update script but no `version.json` (or the other way round). The messages are the ones `hole start` prints. The start options (`--library`, `--env`, `--with-docker`, `-d`, …) and agent arguments after `--` are rejected too, since they do not change the printed settings.
- **Exit `0` does not promise that `hole start` succeeds.** It does not ask the [project trust](#project-trust) question, does not check that a `HOLE_SETTINGS_FILE` / `HOLE_PROJECT_SETTINGS_FILE` lies outside the project, its includes, libraries and worktrees (that depends on `--library` and git), and does not parse `network.allow`, `network.hostGatewayDomains` or `network.subnetPool` beyond the schema, resolve hook scripts, build images or check the container runtime.
- **No side effects:** no prompt, no hooks, no container runtime call, no log file, no update check, nothing written to disk.

The document follows the [settings schema](#configuration): keys are added as settings are added, and keys that are removed go through the same removed-key errors as `hole start`. Available since Hole 2.8.0. Tools that need this command should check the Hole version (`hole version`): older versions answer `hole settings resolve` with *invalid settings subcommand 'resolve'* and exit `1`, which cannot be told apart from invalid settings by the exit code.

#### Stopping a sandbox from another program

A program that runs `hole start` (an IDE plugin, for example) and wants to stop the sandbox must send SIGINT to `hole start`'s **process group**, the way a terminal's Ctrl-C does. Signalling only the `hole` process also tears the sandbox down, but if it arrives during an image build or a container start, the teardown waits until that step finishes, which can take minutes; the group signal stops the running step too.

- Launch `hole start …` directly as the process of the pty, so that it leads its own process group. If a shell wrapper is unavoidable, it must `exec hole …`, so the PID stays the group leader.
- Stop with `kill -INT -<pid>` (note the minus: the group), or the equivalent call of your platform. Check that a negative PID really reaches `kill(2)`.
- Do not kill the process *tree*: that also signals Hole's teardown watchdog, which runs in its own session on purpose.
- Do not write Ctrl-C (`0x03`) to the pty: once the terminal is attached to the agent it is in raw mode, and the byte reaches the agent as a keystroke instead of a signal.
- After signalling, poll `hole list --json --no-gc <id>` (it reports `stopping`) until it prints `[]` and the process has exited.

Closing the pty sends SIGHUP to the foreground process group, which Hole handles with the same teardown.

## Installation

Hole is a single static binary. Install it with:

```sh
curl -fsSL https://raw.githubusercontent.com/lukashornych/hole/main/install.sh | bash
```

The installer detects your OS and architecture, downloads the release binary, verifies its
checksum, and installs it to `~/.local/bin/hole`. Make sure that directory is on your `PATH`. If
another `hole` comes earlier in your `PATH` — a `go install` build in `~/go/bin`, typically — the
installer names it, because that one keeps answering and the install would look like it failed.

Upgrading from 1.x is not just this command: exit your running sandboxes and uninstall 1.x first —
see [upgrading](MIGRATION.md#upgrading).

Requirements: **docker or podman with the compose plugin** — Docker Engine 26+ with Compose 2.26+
(any current Docker Desktop, OrbStack, Colima or Rancher Desktop), or Podman with volume `subpath`
support and `catatonit` installed (Podman's container init, packaged with Podman on most systems). That is all — Hole embeds everything else it needs. An older engine still works, but
[excluded directories](#file-exclusions) are then held in memory instead of on disk, and Hole warns
about it on every start.

Supported platforms: Linux (amd64/arm64, including WSL) and macOS 13 Ventura or later (Intel/Apple
Silicon). On macOS 12 stay on the last release built before Go 1.27 — `hole update` does not check
the OS version and would install a binary that does not start.

### Install with `go install`

With a Go 1.27+ toolchain you can build Hole from source instead of downloading a release:

```sh
CGO_ENABLED=0 go install github.com/lukashornych/hole/v2/cmd/hole@latest
```

The binary lands in `$(go env GOBIN)`, or `$(go env GOPATH)/bin` (usually `~/go/bin`) when `GOBIN`
is unset — make sure that directory is on your `PATH`, and note it is *not* where the installer
puts Hole, so having both means two `hole` binaries and `PATH` order decides which one runs.
No other tooling is needed — every runtime asset is embedded in the binary. `CGO_ENABLED=0` is what
keeps it static like the released binary; without it, a machine with a C toolchain links it against
the system libc.

Pin an exact release with its tag (`@v2.0.0`) or an arbitrary state with a commit SHA. The `/v2` in
the path is the module's major version, not a typo — Go requires it for a 2.x module, and it stays
there unchanged for every 2.x release, so `@latest` gives you the newest 2.x (a future 3.0 would
live at `/v3` and `@latest` here would never cross to it).

Such a build knows which version it is — `hole version` prints e.g. `2.0.0 (go install)` — and
behaves like a release install in every respect but one: **`hole update` refuses**, because replacing
a binary you built from source with a downloaded one is not its job. It still tells you when a newer
release exists, with the command that upgrades you:

```
A new version of hole is available: 2.1.0 (installed: 2.0.0) — upgrade with:
  go install github.com/lukashornych/hole/v2/cmd/hole@latest
```

An install pinned to a commit (`@<sha>`) has no comparable version number, so it gets no such notice.
`hole uninstall` works either way — it removes whichever binary is running, wherever `go install` put
it.

### Supported Docker runtimes

Hole works with Docker Desktop, OrbStack, Colima, Rancher Desktop and rootless Podman. Set
`HOLE_RUNTIME=podman` to force a runtime when both are installed.

On macOS with Docker Desktop's **Docker VMM** (libkrun), keep Hole up to date. That virtual
machine manager drops nested mounts about a second after a container starts, and Hole used one to
hide every excluded *directory* — so on those versions `files.exclude` silently exposed them.
Directories are now hidden with a per-sandbox Docker volume the VMM does not touch, and every
excluded path is verified inside the container as soon as it is up. On an older Hole, switch Settings →
General → Virtual Machine Options to the **Apple Virtualization framework** instead.

The sandbox network is created from Hole's own address pool (`10.222.0.0/16` by default), so
Docker's default pools stay untouched. If that range collides with a VPN or LAN of yours, see
[subnet pool](#subnet-pool).

### Update

```sh
hole update
```

Hole compares your version against the latest release, verifies the checksum of the new binary,
and replaces itself in place. Every `hole start` also does a silent one-second check and tells
you when a newer version exists.

### Uninstall

```sh
hole uninstall
```

Removes Hole's containers, networks, volumes and images, then the binary. Your settings, custom
agents and logs in `~/.hole` are only removed if you confirm. A file named by
[`HOLE_SETTINGS_FILE`](#alternative-global-settings-file) is not Hole's and is never removed. If no container runtime is available,
the uninstall says so, names what it could not remove, and still takes the binary — a stopped daemon
must not leave you with Hole installed.

## Agents

Supported out of the box: [Claude Code](https://claude.com/product/claude-code), [Gemini CLI](https://github.com/google-gemini/gemini-cli), [Codex CLI](https://github.com/openai/codex). You can also add [your own](#custom-agents). Inside the sandbox the builtin agents are callable by their name (`claude`, `gemini`, `codex`) — from a shell as well as from a plugin, MCP server or hook that runs them without one; a custom agent opts in with [`command-bare.json`](#custom-agents).

All enabled agents are installed into one sandbox image; the agent you name on the command line only decides what starts.

### Claude Code

```shell
hole start claude .
```

#### Authentication

You can authenticate with any available method. To stay authenticated across sandbox instances, add this [inclusion](#file-inclusions) to `settings.json`:

```json
{
  "files": {
    "include": {
      "~/.claude": "~/.claude"
    }
  }
}
```

This keeps your Claude settings in sync between sandboxes and your host system. If you also run Claude on the host with different settings, mount the sandbox's `~/.claude` from another host folder:

```json
{
  "files": {
    "include": {
      "~/hole/agents/claude": "~/.claude"
    }
  }
}
```

The **important** part is that the host folder exists before starting the sandbox.

#### Adding marketplaces

Marketplaces are usually added via SSH repositories, but you generally don't want to give your SSH keys to the agent. You can add them over HTTPS instead:

```shell
/plugin marketplace add https://github.com/anthropics/claude-plugins-official.git
```

Allow the marketplace domain in [network access](#network-access). For a private marketplace you will also need authentication, usually a personal access token:

```shell
/plugin marketplace add https://{username}:{pat}@gitlab.mydomain.com/internal/claude-marketplace.git
```

#### MCP servers from your host

MCP servers you registered on the host with `claude mcp add` live in `~/.claude.json`, which the sandbox does not share (mounting it would share the whole file both ways). Hole can copy selected servers into the sandbox's own Claude configuration at every start:

```json
{
  "agents": {
    "claude": {
      "hostConfig": {
        "userMcpServers": true,
        "localMcpServers": ["jira", "context7"]
      }
    }
  }
}
```

- `userMcpServers` — servers added with `claude mcp add --scope user` (top-level `mcpServers`).
- `localMcpServers` — servers added with plain `claude mcp add` for the project you start (`projects[<project>].mcpServers`). Claude keys them by the main repository, so every worktree of a repository shares them. Project-scope servers (`.mcp.json`) need nothing: the project is mounted.
- Each takes `true` (all servers), `false` (none — the way to switch off a selection from a lower settings layer) or a list of server names. Lists from several layers are combined; a project list narrows a global `true`.

The copy is one-way and fresh on every start: nothing the sandbox does reaches your host's `~/.claude.json`, and a server a [`prestart` hook](#hooks) adds or removes with `claude mcp` still has the last word. On a name clash the host's definition replaces the sandbox's whole. Nothing else is copied — not your account, history, project approvals or MCP OAuth credentials (those are in the keychain or `~/.claude/.credentials.json`), so a server that uses OAuth may ask you to sign in again.

**The servers carry their tokens** (`env`, `headers`, URLs) into the sandbox, where the agent can read them. The servers are copied whenever Claude is installed in the sandbox image (`container.enabledAgents`), not only for `hole start claude`: a `claude` run from a shell, a hook or another agent sees them too. A project's own settings file needs your [trust](#project-trust) for this setting.

Hole checks what it copied and tells you what will not work, but changes nothing:

- **stdio servers** run a command, which has to exist in the sandbox image. Hole looks for each command inside the sandbox once it is up and warns about the ones it cannot find — install them with [`dependencies`](#dependencies) or [`hooks.setup`](#hooks). A `docker` or `podman` command also needs [Docker-in-Docker](#docker-in-docker).
- **http and sse servers** need their host in [`network.allow`](#network-access). Hole prints the hosts the allow-list does not cover as entries ready to paste (an OAuth server may need its sign-in host too, which Hole cannot know). A server registered as `localhost` (or `127.0.0.1`) points at the sandbox itself inside it; register it as `host.internal:<port>` and add that to [`network.hostGatewayDomains`](#host-gateway-domains) instead.

If the servers cannot be merged into the sandbox's configuration, the start fails: you asked for servers the agent would otherwise run without. Problems on the host side — no `~/.claude.json`, a name that is not registered — only warn.

`CLAUDE_CONFIG_DIR` is respected on both sides. On the host, the servers are read from `$CLAUDE_CONFIG_DIR/.claude.json` when you set the variable. In the sandbox they are merged into `$CLAUDE_CONFIG_DIR/.claude.json` when [`environment`](#environment-variables) sets it:

- If that directory (or `~/.claude.json` itself) comes from your host through [`files.include`](#file-inclusions), the sandbox's Claude already reads your host's own file and its servers — Hole copies nothing and never writes to it.
- If it lies on some other mount (a volume, a tmpfs, a library), Hole does not write there either and warns that the servers were not merged.
- If it is a directory inside the sandbox, Hole creates it with only the servers in it; Claude then runs its first-start onboarding there, as it does without this setting.

### Gemini CLI

```shell
hole start gemini .
```

#### Authentication

You can authenticate with any available method. To stay authenticated across sandbox instances, add this [inclusion](#file-inclusions) to `settings.json`:

```json
{
  "files": {
    "include": {
      "~/.gemini": "~/.gemini"
    }
  }
}
```

This keeps your Gemini settings in sync between sandboxes and your host system. If you also run Gemini on the host with different settings, mount the sandbox's `~/.gemini` from another host folder:

```json
{
  "files": {
    "include": {
      "~/hole/agents/gemini": "~/.gemini"
    }
  }
}
```

#### Network access

Gemini is allowed `cloudcode-pa.googleapis.com` (login with Google), `generativelanguage.googleapis.com` (`GEMINI_API_KEY`) and `oauth2.googleapis.com` (token refresh) — not `*.googleapis.com`, which would also open `storage.googleapis.com` and every other Google API. Two consequences, both expected:

- A `-n` dump shows `DENIED play.googleapis.com` (usage telemetry) and may show `DENIED www.googleapis.com` (caching your Google account ID, which the CLI logs and moves past). Neither affects the CLI.
- Vertex AI needs its host allowed explicitly, e.g. `"network": {"allow": ["aiplatform.googleapis.com", "europe-west1-aiplatform.googleapis.com"]}`.

The **important** part is that the host folder exists before starting the sandbox.

### Codex CLI

```shell
hole start codex .
```

#### Authentication

You can authenticate with any available method. To stay authenticated across sandbox instances, add this [inclusion](#file-inclusions) to `settings.json`:

```json
{
  "files": {
    "include": {
      "~/.codex": "~/.codex"
    }
  }
}
```

This keeps your Codex settings in sync between sandboxes and your host system. If you also run Codex on the host with different settings, mount the sandbox's `~/.codex` from another host folder:

```json
{
  "files": {
    "include": {
      "~/hole/agents/codex": "~/.codex"
    }
  }
}
```

The **important** part is that the host folder exists before starting the sandbox.

### Custom agents

Any directory under `~/.hole/agents/<name>/` becomes an agent you can start:

```
~/.hole/agents/my-agent/
  command.json       # required — startup command as a JSON array of argv parts
  allow.txt          # required — domains the agent needs (see below)
  install-root.sh    # optional — runs as root during the image build
  install-user.sh    # optional — runs as the sandbox user during the image build
  update-root.sh     # optional — runs as root during an in-place update
  update-user.sh     # optional — runs as the sandbox user during an in-place update
  version.json       # optional — how to read the installed and the latest version
  command-bare.json  # optional — makes the CLI callable as `my-agent` inside the sandbox
  on-start.sh        # optional — runs inside the sandbox at every start, before prestart hooks
```

```json
// command.json
["my-agent", "--yolo"]
```

```
# allow.txt — <host>[:<port>[,<port>...]], ports default to 443,80
api.my-agent.example
*.my-agent.example
```

A custom agent that wraps Claude Code should start it the way the builtin does, `["env", "CLAUDE_CODE_SANDBOXED=1", "claude", "--dangerously-skip-permissions"]`; without the variable, Claude asks whether to trust the project folder on every start.

If your agent's CLI is not on the sandbox `PATH` by itself — typically an npm CLI installed under a pinned nvm Node — add `command-bare.json` with the same command as `command.json` but without the yolo flags; its first item must be a path to the executable (containing `/`), not a bare name, because a bare name is looked up on `PATH`, which the wrapper itself leads. Hole bakes it into the image as a wrapper `~/.local/bin/<agent name>`, which passes its own arguments through, so the CLI runs under that Node whatever nvm's default is:

```json
// command-bare.json
["$HOME/.nvm/versions/node/v22.22.2/bin/node", "$HOME/.nvm/versions/node/v22.22.2/bin/my-agent"]
```

Only the text `$HOME` (or `${HOME}`) is replaced, by the sandbox home; any other `$` stays literal. The command is always named after the agent directory. If `~/.local/bin/<agent name>` already exists when the wrapper is installed — your `install-user.sh` put something there — the image build fails with an error naming the agent; remove one of the two. Setup hooks run after the wrapper is installed, so a hook may deliberately replace it.

`on-start.sh` is baked into the image and runs as the sandbox user at every start of every sandbox that has the agent enabled — whichever agent you start — after the network is up and before your [`prestart` hooks](#hooks). Keep it quick and make it do nothing when there is nothing to do: all start scripts together must finish within 10 seconds of the sandbox container starting, or the start fails. A non-zero exit stops the start; lines `warn: <text>` or `error: <text>` appended to the file named by `$HOLE_AGENT_REPORT` are shown by Hole (the last `error:` line as the reason).

Names must match `^[a-z0-9][a-z0-9-]*$`, and a name that collides with a builtin agent is an error rather than a silent override. Custom agents work everywhere builtins do, including `container.enabledAgents`. Editing a custom agent's files rebuilds the image automatically — except its update files (`update-*.sh`, `version.json`), which are not part of the image.

To take part in [agent updates](#updating-agents), add an update script and a `version.json`:

```json
// version.json
{
  "command": ["$HOME/.local/bin/my-agent", "--version"],
  "latest": { "npm": "@my-org/my-agent" }
}
```

`command` runs inside the sandbox image (`$HOME` is the sandbox home) and must print a version
`x.y.z`; `latest` is either `{"npm": "<package>"}` or `{"url": "<https URL>"}` serving the version as
plain text or as `{"version": "…"}`. An agent has both an update script and `version.json`, or
neither — leave both out to keep a pinned version (the agent is then refreshed only by `-r`). An
enabled agent with just one of them, or with a malformed `version.json`, stops the start with an
error naming the file to fix. An
update script must not change the Node version the agent's command names, must clean its package
manager's cache, and must leave the agent's configuration alone. If the agent runs on an
nvm-installed Node, the script must run that Node's npm by absolute path (e.g.
`$HOME/.nvm/versions/node/v22.22.2/bin/npm`): a setup hook may have made another Node nvm's default,
and its npm would update a CLI the agent never runs.

## Configuration

Two optional files, sharing one schema:

- `~/.hole/settings.json` — global defaults (or the file named by [`HOLE_SETTINGS_FILE`](#alternative-global-settings-file))
- `<project>/.hole/settings.json` — per-project settings (or the file named by [`HOLE_PROJECT_SETTINGS_FILE`](#alternative-project-settings-file))

They are merged: objects deep-merge with the project winning, arrays concatenate (global first) and deduplicate, and scalars are overridden by the project.

Add the schema reference for editor completion:

```json
{
  "$schema": "https://raw.githubusercontent.com/lukashornych/hole/main/assets/schema/settings.schema.json"
}
```

`hole settings create project .` (or `hole settings create global`) writes this snippet for you, creating `.hole/` if needed. It refuses to touch an existing file unless you pass `--overwrite`, which replaces the file with the snippet, or `--append`, which sets the snippet's top-level fields in your file, replacing any it already has, and keeps your key order but normalises the indentation to two spaces.

`hole settings open project .` (or `open global`) starts `$VISUAL` / `$EDITOR` (or `vi` when neither is set and you are at a terminal) on an existing file; when the file is missing it fails and names the `hole settings create …` command to run. After the editor closes, the file is validated and any problem is reported exactly as `hole start` would report it; at a terminal you are offered to reopen the editor (`[Y/n]`), otherwise the command exits non-zero and the file stays as you saved it.

`hole settings get project .` (or `get global`) prints the absolute path of the settings file `hole start` would read, and nothing else, so wrappers can use `"$(hole settings get project .)"`. It exits non-zero when the file does not exist.

`hole settings resolve claude .` (or `claude:research .` for a profile) prints the merged settings a sandbox for that agent and project would run with, as JSON; see [Machine-readable settings](#machine-readable-settings).

`create`, `open` and `get` act on the file `hole start` reads, including the file named by `HOLE_SETTINGS_FILE` / `HOLE_PROJECT_SETTINGS_FILE`; `resolve` reads both files the same way. Only `create` writes a missing file.

All path-valued settings support `$VAR`/`${VAR}` expansion, `~/` (your home on the host side, the sandbox home on the container side), and paths relative to the project directory.

### Alternative global settings file

A tool that wraps Hole can hand it a different global settings document without touching `HOME`:

```sh
HOLE_SETTINGS_FILE=/path/to/generated-settings.json hole start claude .
```

- The file **replaces** `~/.hole/settings.json` for that run — the two are not merged. The project's `.hole/settings.json` is merged on top as usual.
- Only the settings document moves. `~` keeps meaning your real home, so `~/…` paths in project settings still resolve where they always did, and custom agents, [project trust](#project-trust), logs and the running-sandbox registry stay in `~/.hole`.
- It must be an absolute path to an existing file; anything else stops the start instead of silently falling back to the default settings.
- `hole settings create|open|get global` act on this file, and `hole settings resolve` reads it, when the variable is set; `create` is the one command for which it need not exist yet.
- It must not lie inside the project or inside any included, library or worktree path: the global file is trusted without a prompt, so an agent that could edit it could add a `hooks.setupHost` that runs on your host at the next start. Hole refuses to start in that case (symlinks are followed).
- Relative paths inside it (hook scripts, for example) resolve against the **project**, like in any settings file — a wrapper shipping scripts beside the file should reference them by absolute path.

### Alternative project settings file

A wrapper can likewise replace the project's own settings document:

```sh
HOLE_PROJECT_SETTINGS_FILE=/path/to/project-settings.json hole start claude .
```

- The file **replaces** `<project>/.hole/settings.json` for that run — the two are not merged, and the in-repo file is ignored completely (Hole says so when it exists). The global settings (`~/.hole/settings.json` or [`HOLE_SETTINGS_FILE`](#alternative-global-settings-file)) are merged underneath as usual, and profiles resolve across both.
- **The in-repo `files.exclude` no longer applies.** Secrets the repository asks to hide stay visible to the agent unless the override or the global settings exclude them too.
- Only the main project is affected. Libraries, derived worktrees and worktree-pool checkouts keep reading their own `.hole/settings.json`.
- It is still subject to [project trust](#project-trust), exactly like the in-repo file: a wrapper that must not prompt passes `--trust-project`, and an override asking for a different set of grants asks again.
- It must be an absolute path to an existing file; anything else stops the start instead of silently falling back to the in-repo file.
- `hole settings create|open|get project <path>` act on this file, and `hole settings resolve` reads it, when the variable is set; `create` is the one command for which it need not exist yet.
- Relative paths inside it resolve against the **project**, like in any settings file.
- A wrapper that passes `--trust-project` on every run must not keep the file inside a path mounted into any sandbox: an agent could plant grants there that the next start accepts without asking, and unlike the in-repo file the override is not under the repository's review.

### Project trust

`~/.hole/settings.json` is yours. A project's `.hole/settings.json` is *repository content* — and some settings reach outside the sandbox, which is exactly what you are pointing an agent at a repository to avoid. So the first time a project asks for one of them, Hole shows you what it wants and asks:

```
  The project's own settings ask for access beyond the sandbox:
  /home/you/repo/.hole/settings.json

    hooks.setupHost — runs a script on your host before the sandbox is created
        .hole/setup-host.sh
    files.include — mounts host paths into the sandbox (entries marked "docker" also into the privileged Docker-in-Docker sidecar)
        ~/.ssh -> ~/.ssh
        ~/.m2/settings.xml -> ~/.m2/settings.xml (docker)
    agents.claude.hostConfig — copies MCP servers from your ~/.claude.json, with their tokens, into the sandbox
        userMcpServers: all
        localMcpServers: jira
    network.allow — widens the sandbox's network allow-list
        uploads.example.com

  Trust them only if you trust this repository's contents.

  Trust this project? [y/N]
```

Answering no starts nothing at all — no container, and none of the scripts above. The settings that need confirmation are the ones whose effect leaves the sandbox:

| Setting | What the project is asking for |
|---|---|
| `hooks.setupHost`, `hooks.cleanupHost` | run a script **on your host**, as you |
| `files.include`, `libraries` | mount host paths into the sandbox — an include marked `(docker)` also into the privileged sidecar |
| `agents.claude.hostConfig` | copy [MCP servers from your host](#mcp-servers-from-your-host), with their tokens, into the sandbox |
| `container.docker` | add the privileged Docker-in-Docker sidecar |
| `git.worktreePool` | create a worktree directory next to your project and mount it read-write |
| `network.hostGatewayDomains` | reach services running on your host |
| `hooks.setup`, `dependencies`, `container.aptMirrors` | run or download during the image build, which uses your host's network rather than the gateway |
| `network.allow` | widen the network allow-list — every destination the sandbox may reach is also somewhere it can send the project's contents |

Everything else in a project file is confined to the sandbox and never prompts — `files.exclude` only takes access away, and `environment`, `agents.*.args`, `container.baseImage`, `hooks.prestart` and `network.subnetPool` act inside the container, which is the boundary. `container.dockerRootless` is not gated either — in either direction: `true` only takes privilege away from a sidecar that `container.docker` or `--with-docker` already asked for, while a project's `false` overrides a global `true`, so `--with-docker` in that project starts the privileged sidecar without asking. `git.worktreeLinks` is not gated either: it mounts checkouts of the repository you already pointed Hole at, and creates nothing. `network.bridgeNetfilterFix` is not gated because its only effect is a firewall rule scoped to the sandbox's own bridge — it opens nothing beyond what a sandbox already has (see [Hosts that filter bridged packets](#hosts-that-filter-bridged-packets-wsl-kubernetes-hosts)).

A yes is remembered in `~/.hole/trust.json`, keyed by project path and by *what* you accepted: editing an ungated setting later changes nothing, but a project that starts asking for more asks again. Delete the file (or the project's entry) to be asked afresh.

Without a terminal — a CI job, a piped run — there is nobody to ask, so an untrusted project fails to start instead of being granted silently. Pass `--trust-project` to accept its current requests up front:

```sh
hole start claude . --trust-project -- -p "run the test suite"
```

The flag accepts *whatever the file asks for at that moment* — network keys, host mounts, `hooks.setupHost`, all of it. A CI script that carries it because the project only widens `network.allow` today also pre-approves a host hook the repository adds tomorrow.

Inside the sandbox, Claude Code's own "Do you trust this folder?" prompt is switched off (Hole starts it with `CLAUDE_CODE_SANDBOXED=1`). The project's `.claude/` settings — permission rules, hooks, MCP servers — therefore apply without that prompt, just as they would after answering yes to it. They can only act inside the sandbox; the agent already runs with `--dangerously-skip-permissions`, and anything that reaches beyond the sandbox goes through Hole's own prompt described above.

### File exclusions

Hide files and directories from the agent:

```json
{
  "files": {
    "exclude": [
      ".env",
      ".env.*",
      "secrets",
      "**/*.pem"
    ]
  }
}
```

Files are replaced with `/dev/null` and directories with an empty directory from a Docker volume the sandbox owns (`hole-sandbox-masks-<instance>`, one per sandbox), so the agent sees nothing. Nothing is copied, moved or deleted on your disk. Patterns support `*`, `?`, `[...]` and `**` (recursive). Exclusions are mirrored onto the Docker-in-Docker sidecar, so a container started inside the sandbox cannot bind-mount its way to them either.

Anything the agent writes **into** an excluded directory lands in that volume and is gone when the sandbox exits — the real directory on your disk is never touched. It is writable and executable, so a build that fills an excluded `node_modules` or `target` and runs the binaries it put there works as before. The volume lives on Docker's disk — on macOS that is the Docker VM's disk image, not your Mac's — so several sandboxes each writing a multi-gigabyte `target` need room there.

On an engine older than Docker Engine 26 / Compose 2.26, which cannot mount part of a volume, Hole falls back to an in-memory filesystem (tmpfs) for excluded directories and prints a warning saying so. The same applies to podman with podman-compose as its compose provider. Everything above still holds, except that what the agent writes into an excluded directory then counts against the container's memory, which `container.memoryLimit` bounds — a build that writes gigabytes there needs a limit sized for it, or an engine update.

As soon as the container is up, and before your terminal is attached to it, Hole checks inside the container that every excluded path is really hidden, and refuses the sandbox if one is not. The check runs once, right after creation. A container runtime can accept a mount and then drop it a moment later — Docker Desktop's **Docker VMM** (libkrun) does that to nested mounts — and from the outside such a sandbox looks perfectly healthy while the agent reads what you meant to hide. If the refusal ever names paths on macOS, switching Docker Desktop to Settings → General → Virtual Machine Options → **Apple Virtualization framework** is the known workaround.

Three things to know about how patterns are matched:

- **A pattern matching nothing is a warning, not an error.** That is deliberate: exclusions are meant to be written once in your global settings for files only *some* projects have (`.env`, `**/*.pem`), and erroring would make one shared default refuse to start every project without them. The cost is on you — a typo hides nothing and only warns. Hole prints a single warning with the number of entries that matched nothing (`3 excluded paths were not found, skipping.`); start with `--show-ignored-exclude-paths` to list them one by one, which is how to check for a typo when a project holds something that matters. The list is also always in the [run log](#logs). Because global patterns also apply to every library and worktree mount, each checkout that does not contain the file adds one to the count.
- **Patterns do not follow symlinked directories**, matching bash `globstar`: if `secrets` is a symlink, `secrets/**` matches nothing. Name the link itself (`"secrets"`) and the whole directory is hidden.
- **Where a pattern applies depends on which settings file it comes from.** Patterns in your **global** settings apply to the project *and* to every library and git-derived worktree mount — that is what makes one global `.env` rule protect every checkout Hole exposes. Patterns in a **project's** `.hole/settings.json` apply to that project's directory only, and a **library's** own `.hole/settings.json` adds to the global set for that library's mount alone. `files.exclude` never reaches into `files.include`: an included path like `~/.claude` is mounted whole or not at all — there is no way to hide part of it.

### File inclusions

Mount extra host paths into the sandbox:

```json
{
  "files": {
    "include": {
      "~/.npmrc": "~/.npmrc",
      "~/.gitconfig": "~/.gitconfig",
      "/opt/shared-data": "/data"
    }
  }
}
```

Keys are host paths, values are container paths. A missing host path is a warning and the entry is skipped. Two inclusions resolving to the *same* container path is an error — see [profiles](#profiles) for why that matters.

An entry can also be written as an object to expose it to the [Docker-in-Docker sidecar](#docker-in-docker) as well:

```json
{
  "files": {
    "include": {
      "~/.npmrc": "~/.npmrc",
      "~/.m2/settings.xml": { "path": "~/.m2/settings.xml", "docker": true },
      "~/.m2/repository": { "path": "~/.m2/repository", "docker": true }
    }
  }
}
```

`docker: true` mirrors the entry onto the sidecar at the *same* container path, so a container started inside the sandbox can bind-mount it directly:

```sh
docker run --rm -v /home/you/.m2/settings.xml:/root/.m2/settings.xml maven mvn ...
```

Note the source path: `~/` in a container path resolves to the sandbox home, and that absolute path is what both the agent and the daemon see. Remapping to wherever the image expects the file belongs in the `-v` argument, not in Hole's settings. Files and directories both work, the mount is read-write exactly like the agent's, a missing host path warns and is mirrored nowhere, and the flag is a silent no-op when the sidecar is off — so it can live in your global settings while `--with-docker` is decided per run.

This can never give the sidecar more than the agent has. The agent holds `DOCKER_HOST` and therefore drives the daemon, so any path the daemon can bind-mount it can already read; the flag only decides whether a container started inside the sandbox can bind-mount the path *directly* instead of the agent having to copy it in.

### Libraries

Mount sibling projects or dependencies, read-only by default:

```json
{
  "libraries": {
    "~/projects/shared-lib": "/libs/shared-lib",
    "~/projects/other-lib": { "path": "/libs/other-lib", "readwrite": true }
  }
}
```

Or ad-hoc:

```sh
hole start claude . --library ~/projects/shared-lib
hole start claude . --library ~/projects/other-lib:/libs/other:rw
```

Without `MOUNT`, `--library` mounts the directory at its own host path — the same place the project and the [git-derived checkouts](#git-worktrees) land — so symlinks, `go.mod` replaces and other references that record an absolute path keep resolving. `settings.json` has no such default: `libraries` values are always explicit container paths.

Both sides accept paths relative to the project directory. Because the project is mounted at its own host path, a sibling checkout written the same way on both sides lands at its own host path too, and the settings file stays portable between machines:

```json
{
  "libraries": {
    "../library-a": "../library-a"
  }
}
```

A relative container path inside the project (`"~/projects/shared-lib": "libs/shared-lib"`) mounts the library into the project tree, read-only unlike the same entry in `files.include`. In the global settings, relative paths resolve against whichever project is opened.

Your global `files.exclude` applies to every library mount. If a library has its own `.hole/settings.json`, only its `files.exclude` entries are honored on top of that, scoped to that library's mount; the project's exclusions never reach a library.

With [Docker-in-Docker](#docker-in-docker) on, libraries are also mounted into the sidecar at the same paths, so a container the agent starts can bind-mount one:

```sh
docker run -v /libs/shared-lib:/x alpine ls /x
```

A read-only library stays read-only there. Builds never needed this — `docker build` and `buildx` stream the context from the client — only a run-time bind mount does.

### Git worktrees

With `worktreeLinks` enabled, Hole mounts the checkouts related to your project automatically — the main repository when you are in a linked worktree (a linked worktree's `.git` is only a pointer, so git would not work without it), and every linked worktree when you are in the main repository. Each is mounted at its own absolute path. Add it to your settings:

```json
{
  "git": {
    "worktreeLinks": "ro",
    "worktreePool": false
  }
}
```

`worktreeLinks` is `"off"` (default), `"ro"`, or `"rw"`. Explicit `libraries`/`--library` entries for the same path win. If `git` is not installed, this is skipped silently.

This applies **only when the project directory is the root of a checkout**. Start a sandbox in a subdirectory of a repository — `hole start claude ~/projects/monorepo/services/api` — and you get no related checkouts and no pool: the repository above the project is exactly what picking a subdirectory kept out, and mounting it would not help git either, because `.git` stays outside the mount (so git is unavailable inside such a sandbox regardless).

#### A place to create worktrees

The checkouts above are the ones that already existed when the sandbox started. A worktree the agent creates *during* a session lands in the container's writable layer and is lost at exit — while the admin entry it wrote into your repository survives, pointing at a directory that is no longer there.

`"worktreePool": true` fixes that. Started in the main repository, Hole creates a sibling directory of your project and mounts it read-write:

```
~/projects/myapp             # your project
~/projects/myapp-worktrees   # the pool
```

so `git worktree add ~/projects/myapp-worktrees/feature-x` inside the sandbox produces a checkout that is still valid on the host afterwards. Hole creates the directory and **never** deletes it — the checkouts in it are yours. Remove them with `git worktree remove` (or `git worktree prune`), not `rm -rf`, so the repository's admin files stay consistent.

The two mechanisms divide the work by location: a checkout inside the project comes with the project mount, one inside the pool with the pool mount, and any other one gets its own `worktreeLinks` mount. So `"worktreeLinks": "ro"` plus a pool means existing outside checkouts stay read-only while the pool — whose whole purpose is to be written to — is read-write.

The pool is only mounted when you start the sandbox **in the main repository**: from a linked worktree `git worktree add` cannot write the main repository's admin files anyway. `"worktreeLinks": "off"` — the default — switches the pool off too, and in a project settings file the pool needs your confirmation once, because it creates a host directory outside the project.

Tell your agent about it in the project's own instructions (`CLAUDE.md`, `AGENTS.md`, `GEMINI.md` — Hole does not write these for you):

````markdown
## Git worktrees

If `$HOLE_WORKTREES_DIR` is set, create git worktrees inside it:

```sh
git worktree add "$HOLE_WORKTREES_DIR/<branch>" <branch>
```

Worktrees created anywhere else exist only inside the sandbox and are lost when it exits. If the
variable is not set, use the project's usual location.
````

Keep the `if` — that file is read by agents running on your host too, and inside a sandbox the variable is unset whenever the pool is not mounted (started in a linked worktree, `worktreeLinks: "off"`, or the pool disabled). Unconditional instructions would degrade into `git worktree add /<branch>` in every one of those cases.

**A worktree created mid-session gets no `files.exclude` over-mounts.** The mount set is fixed when the sandbox starts, so only checkouts that already existed then have their secrets hidden — each according to your global `files.exclude` plus its own `.hole/settings.json`, exactly as a library does. This is the sharp edge of the mode's benefit: the sandbox cannot hide what did not exist yet.

### Network access

The sandbox has **no route to the internet** except through Hole's gateway, which denies everything by default — on every protocol and port. `network.allow` is the allow-list (1.x called it `domainWhitelist`; see [MIGRATION.md](MIGRATION.md#networkdomainwhitelist-and-networkallowedports--networkallow)). Put it in `~/.hole/settings.json` for every project, or in `<project>/.hole/settings.json` for one project — the lists are merged, and a project-file entry only takes effect once you have accepted that project's settings (see [Project trust](#project-trust)). Allow what the project needs:

```json
{
  "network": {
    "allow": [
      "api.github.com",
      "github.com:22,443",
      "*.npmjs.org",
      "db.example.com:5432",
      "10.0.0.5:22,2222",
      "192.168.1.0/24:8080"
    ]
  }
}
```

Entry grammar: `<host>[:<port>[,<port>...]]`

| Host form | Matches |
|---|---|
| `example.com` | that exact name — **not** `api.example.com` |
| `*.example.com` | every name under it, at any depth (`api.example.com`, `a.b.example.com`) — **not** `example.com` itself |
| `10.0.0.5` | one IPv4 address |
| `10.0.0.0/24` | an IPv4 range |

Rules that trip people up:

- **Each entry stands alone.** `github.com` does not cover `api.github.com`, and `*.github.com` does not cover `github.com`. To reach a site and its subdomains, list both: `"example.com", "*.example.com"`.
- **Listing ports replaces the default, it does not add to it.** `example.com` means `example.com:443,80`; `github.com:22,443` allows 22 and 443 and *not* 80. Ports apply to **TCP and UDP** alike.
- **The same host may appear more than once** — for example in the global and the project file — and its ports are merged.
- **Only these forms are accepted.** No scheme (`https://example.com`), no path, no port ranges, no IPv6, and `*` only as the leading label (`*.example.com`, never `api.*.com` or `*example.com`). A malformed entry is a startup error, not a warning, because a wrong allow-list makes the sandbox unsafe.
- **The image build is not filtered.** `dependencies` and `hooks.setup` run on your host's network, so package repositories they use need no entry — only what the agent reaches *at runtime* does.
- `-u` disables filtering for one run when you need to work unrestricted.

How it works: the gateway is the sandbox's DNS server, router and firewall. A name you have not allowed does not resolve at all (a fast `NXDOMAIN` rather than a timeout), and an address is only reachable if the sandbox's own resolver handed it out for an allowed entry. So hardcoded IPs, third-party resolvers (`dig @8.8.8.8`) and DNS-over-TLS are all denied too.

Because filtering happens at the network layer, **no tool needs proxy configuration** — ssh, git over ssh, database clients, raw sockets and UDP all work as long as you allow the host and port.

Every **enabled** agent's own domains are always allowed, so the agent CLI works with empty settings — and because one image installs all of them, an agent that launches another agent works too. That does mean `hole start claude .` also permits codex's and gemini's endpoints; set [`container.enabledAgents`](#container-settings) to just the agent you use if you want a narrower surface — globally, so all your sandboxes share one narrower image, or in a project, which gives that project its own image. Each agent's list names the specific hosts its CLI needs, never a wildcard over a namespace shared with other tenants, and optional traffic such as usage telemetry is left out — allow it yourself if you want it.

Use `-n` to discover what a project needs: it writes every domain the sandbox resolved or was refused to `~/.hole/logs/{project}/network-access-{agent}-{id}.log`.

Known limitation: once an allowed name resolves to an address, that address stays reachable for the sandbox's lifetime, so an agent could in principle reach a *different* site sharing that address (common with CDNs).

The `-n` dump is a record of what the gateway's resolver was asked, not of every egress attempt. Two things are missing from it: direct-IP attempts blocked by the firewall, because they never produce a DNS query, and names the container's own resolver answers by itself — Docker's embedded `127.0.0.11` is what the sandbox asks first, with the gateway as its upstream, and it answers container names on the sandbox network without forwarding the query. Neither is a way out of the sandbox (the firewall still decides what is reachable); they are gaps in the log, so treat the dump as "what the project asked to resolve", not as an audit trail.

### Host gateway domains

Let the sandbox reach services running on your host. Inside the sandbox the host is reachable under the name `host.internal`; `hostGatewayDomains` says which of its ports the sandbox may use:

```json
{
  "network": {
    "hostGatewayDomains": [
      "host.internal:5432,8080"
    ]
  }
}
```

To reach a service on your machine from the sandbox:

1. **Bind the service to `0.0.0.0`, not `127.0.0.1`.** On native Linux a service listening on loopback only is unreachable from any container, whatever the DNS says — start it with `--host 0.0.0.0`, `kubectl port-forward --address 0.0.0.0 …`, `docker run -p 0.0.0.0:5432:5432 …` and so on. Docker Desktop and OrbStack proxy loopback, so it works there without the change.
2. **List the port under `host.internal` in `network.hostGatewayDomains`**, as above. The port list is required (see below).
3. **Connect to `host.internal:<port>` from inside the sandbox** — `psql -h host.internal -p 5432`, `http://host.internal:8080`, and so on. Where the host service says `localhost`, the sandbox says `host.internal`.

Each name in the list resolves to the Docker host gateway — the address your container runtime gives containers for the machine Hole runs on. `host.internal` is the name Hole documents, but any other name works the same way as an alias (`"mydb.local:5432"` makes `mydb.local` resolve to your host too). Explicitly *not* `localhost` or `127.0.0.1`: inside the container those are the container itself.

Other things to know:

- **The port list is required.** The firewall matches the host gateway *address*, not the name, so a port-less entry would expose every service on your machine — SSH, a TCP-exposed Docker socket, databases, anything bound to `0.0.0.0`. Several entries for the same name merge into one, opening the union of their ports.
- **A project-file entry needs the trust prompt.** `hostGatewayDomains` in `<project>/.hole/settings.json` only takes effect once you have accepted that project's settings; see [Project trust](#project-trust).
- **A settings change needs a restart.** The gateway reads its configuration once at startup, so exit the sandbox and run `hole start` again — a running sandbox will not pick the new entry up. To add an entry to a running sandbox without a restart, use [`hole modify`](#changing-the-network-of-a-running-sandbox).

The ports are unioned across *all* entries: with `"host.internal:5432"` and `"mydb.local:8080"` the sandbox can reach the host gateway IP on both 5432 and 8080, directly and without DNS. The names choose what resolves, not what the firewall permits.

If the runtime offers no usable host gateway address at all, the sandbox refuses to start and says so, rather than starting with the feature quietly broken.

**Subdomains work the opposite way from `network.allow` above.** There is no `*.` syntax here — `"*.mydb.local:5432"` is rejected — but each entry claims the whole name *and everything under it*: with `"mydb.local:5432"` the names `db.mydb.local` and `a.b.mydb.local` resolve to the host gateway too. That is not extra reach (the firewall matches the address and the port union regardless of name), but it does mean **an entry whose name overlaps a real domain hijacks that entire domain for the sandbox**. `"example.com:8080"` makes `api.example.com` resolve to your host gateway even when `api.example.com` is in `network.allow`, so the real site becomes unreachable from the sandbox. Use names you control, ideally under a suffix that cannot resolve publicly (`.local`, `.internal`, `.test`).

### Changing the network of a running sandbox

A settings change needs a restart, which ends the agent's session. `hole modify` changes the allow list of a **running** sandbox instead, and the change lasts exactly as long as that sandbox: it is never written to a settings file, survives a restart of the gateway container, and a new `hole start` always begins with the allow list from your settings again.

```sh
hole modify . network.allow add example.com "*.npmjs.org" db.example.com:5432
hole modify . network.allow remove example.com
hole modify . network.allow list            # effective list, with where each entry came from
hole modify . network.allow list-blocked    # names the sandbox asked for and was refused
hole modify . network.allow                 # interactive editor (same as `edit`)
hole modify . network.hostGatewayDomains add host.internal:3000
```

`hole modify {path} {setting} [{operation} [{value}...]] [--instance-id ID] [--json]`

- **`{path}`** is the project directory exactly as the sandbox was started for (`.` works); a subdirectory does not select its parent's sandbox. With several sandboxes running for the project, a terminal asks which one, and anything else fails with their IDs — pass `--instance-id` to pick one directly.
- **`{setting}`** is `network.allow` or `network.hostGatewayDomains`, with the same entry grammar as in the settings file. No other setting can change at runtime.
- **Operations**: `add` and `remove` take one or more values and apply them in one step; `remove` only removes entries `hole modify` added — entries from your settings or an agent's built-in list stay. Adding an entry that is already allowed does nothing. `list` shows every effective entry with its source (`settings`, `agent:<name>` or `runtime`). `list-blocked` (`network.allow` only) shows the names the gateway refused, newest first, with how often and when — handy right after the agent reports a failed request. `edit` opens an editor with an *Allowed* and a *Blocked* tab: stage new entries (`n`), removals (`d`), or allow a refused name (`a`, `p` for other ports, `w` for `*.<parent>`), then apply them all with `s`. Without an operation, `hole modify` opens the editor on a terminal and is a usage error otherwise.
- **`--json`** works with `list` and `list-blocked`:

  ```json
  {"instanceId": "r8tq2c", "entries": [{"entry": "github.com:80,443", "source": "settings"}]}
  {"instanceId": "r8tq2c", "blocked": [{"name": "evil.example.org", "count": 3, "firstSeen": "2026-10-25T10:00:00Z", "lastSeen": "2026-10-25T10:01:00Z"}]}
  ```

  Data goes to stdout, messages to stderr; `add` and `remove` print nothing on success.

Applying a change never restarts the gateway, so open connections — including the agent's own in-flight requests — and every address already resolved stay intact. The gateway switches over in an order that never lets a name resolve before its traffic is permitted, and a failed change is rolled back with the previous allow list still in force.

Not possible at runtime:

- **`docker.io` / `*.docker.io`** — they decide at start whether the [Docker Hub image cache](#docker-in-docker) is attached; add them to your settings and restart.
- **`network.allow` with `-u`** — everything is already allowed. `hostGatewayDomains` can still change.
- **A host gateway domain over an allowed name, or an allowed name under one** — the name would resolve to your host instead of the internet (see [Host gateway domains](#host-gateway-domains)).

`list-blocked` comes from the gateway's DNS log, so like the [`-n` dump](#network-access) it does not show direct-IP connection attempts.

Exit codes: `0` success, `1` usage error, `2` invalid value (malformed entry, `docker.io`, removing a non-runtime entry, a setting that cannot change, `network.allow` with `-u`, a host gateway conflict), `3` no running sandbox for the path (also: still starting, stopping, ambiguous without a terminal, or started by a Hole without `hole modify` — restart it), `4` the gateway could not apply the change and the previous allow list is still in force, `130` interrupted.

### Subnet pool

Each sandbox takes two `/24` networks from Hole's own pool. Change it if the default collides with your VPN or LAN:

```json
{
  "network": {
    "subnetPool": "10.99.0.0/16"
  }
}
```

Must be a `/23` or larger (each sandbox needs two `/24`s). A `/16` supports ~127 concurrent sandboxes.

### Hosts that filter bridged packets (WSL, Kubernetes hosts)

On some hosts — WSL distributions, and any machine where Kubernetes tooling (k3s, kubeadm) or an old daemon config has set `net.bridge.bridge-nf-call-iptables=1` — the kernel pushes even *switched* packets between containers on the same Docker bridge through the host's iptables. Docker's rules for internal networks then drop the sandbox's traffic to its own gateway, and every connection from the agent hangs while DNS still works.

Hole detects and repairs this automatically: when the sysctl is enabled, it inserts a single `ACCEPT` rule into Docker's `DOCKER-USER` chain, scoped to the sandbox's own bridge and to bridged frames only (`-i br-… -o br-… -m physdev --physdev-is-bridged`). The rule re-admits only traffic that never leaves the sandbox's bridge — everything routed off it still hits Docker's isolation rules, so nothing beyond the sandbox's normal reach opens up. The rule is removed when the sandbox exits, and rules of sandboxes that died uncleanly are swept on the next start.

On hosts that don't filter bridged packets (the sysctl is absent or `0` — the common case), no rule is installed; only leftovers of Hole's own rules from sandboxes that died uncleanly are still cleaned up.

To manage the host firewall yourself instead:

```json
{
  "network": {
    "bridgeNetfilterFix": "off"
  }
}
```

With `"off"` on an affected host you need one of these yourself (narrowest first):

- `iptables -I DOCKER-USER -m physdev --physdev-is-bridged -j ACCEPT` — accepts only switched frames that never leave their bridge, for all bridges; Docker's filtering of routed traffic is untouched
- `sysctl -w net.bridge.bridge-nf-call-iptables=0`, persisted in `/etc/sysctl.d/` — host-wide; do **not** use it on a machine that is itself a Kubernetes node (kubeadm and host-mode k3s require the value to be `1`; containerized clusters like k3d are unaffected either way)

If the sysctl is `1` but the daemon has no `DOCKER-USER` chain to repair through (a daemon running the native nftables backend, or started with `iptables: false`), the sandbox refuses to start and says so, rather than starting with every connection dead.

### Dependencies

Extra apt packages baked into the sandbox image:

```json
{
  "dependencies": ["make", "openjdk-17-jdk", "postgresql-client=15+248"]
}
```

Installed during the image build, which uses your host's network, so the Ubuntu repositories do **not** need to be in `network.allow`.

### Container settings

```json
{
  "container": {
    "memoryLimit": "8g",
    "memorySwapLimit": "8g",
    "baseImage": "ubuntu:24.04",
    "docker": true,
    "enabledAgents": ["claude", "codex"],
    "agentUpdateCheck": true
  }
}
```

- `memoryLimit` / `memorySwapLimit` — limits for the agent container
- `baseImage` — must stay Ubuntu 24.04-based (the image build uses apt)
- `docker` — enable the [Docker-in-Docker](#docker-in-docker) sidecar
- `enabledAgents` — which agents get installed into the image (default: all registered agents, including your custom ones). The agent you start must be in this list.
- `agentUpdateCheck` — compare the image's agent versions with the latest releases on start and offer an [in-place update](#updating-agents) (default `true`)
- `aptMirrors` — Ubuntu mirrors the image build downloads packages from, see [below](#apt-mirrors)

The container user mirrors your host user — same username and home path — so agent config paths look identical inside and outside the sandbox. The user has passwordless `sudo`; the container is the boundary, not the user.

**Image sharing:** projects whose settings do not change the image content share one image, so a rebuild in one project benefits all of them. A project that adds a dependency, changes the base image, changes `enabledAgents`, changes the apt mirrors, or has its own setup hook gets its own image — and the start banner tells you which, and why.

#### apt mirrors

By default the image build downloads Ubuntu packages from Canonical's servers. `aptMirrors` points it at mirrors of your choice instead, as an ordered list per architecture — highest priority first:

```json
{
  "container": {
    "aptMirrors": {
      "amd64": ["http://cz.archive.ubuntu.com/ubuntu/", "http://archive.ubuntu.com/ubuntu/"],
      "arm64": ["http://mirror.example.com/ubuntu-ports/"]
    }
  }
}
```

- **apt does the fallback itself.** It uses the first mirror, and when that one fails (an error, a refused connection, an unknown host) it moves to the next one for that file. A mirror that accepts the connection but never answers is the slow case: at least a minute per file, several minutes with apt's default retries, and apt does not remember the failure for the next file. Mirrors that share one IP address and differ only in port may not fall over to each other; use different hosts.
- **The architecture is the one the image is built for**, decided by the build itself — not by your host, which may build through a remote `DOCKER_HOST` or under emulation. List both if a shared project is used on Intel and ARM machines. Ubuntu keeps them in different archives: `ubuntu` for amd64, `ubuntu-ports` for arm64. An architecture without a list keeps Canonical's servers.
- **Every `apt-get` of the image uses them** — base packages, `dependencies` and setup hooks — except Docker's own repository (`download.docker.com`).
- **They replace security updates too** (`noble-security`). A mirror that does not carry `noble-security` gives only a `W:` warning: `apt-get update` still succeeds, and the build finishes **without security updates**. Choose mirrors that carry it, or put Canonical's own server last in the list.
- **Indexes are downloaded without by-hash** for the Ubuntu sources (apt otherwise hangs when the first mirror is unreachable). A mirror caught in the middle of a sync then gives a hash mismatch, and apt moves to the next mirror for that file.
- **Hole adds no fallback of its own.** If every mirror fails, the build fails. Add `http://archive.ubuntu.com/ubuntu/` (amd64) or `http://ports.ubuntu.com/ubuntu-ports/` (arm64) at the end of the list if you want Canonical as a last resort.
- **`http://` only, without credentials.** The stock image has no CA certificates before its first `apt-get`, so an `https://` mirror could not be used in the first step. Packages are verified by the archive signature, not by the transport. A `user:password@` part is refused: the URLs end up in the build log and the trust prompt.
- **Global and project lists merge with the project's mirrors first**, then the global ones; a mirror in both keeps the project's position.
- **Changing the list rebuilds the image**, and a project whose list differs from the global one gets its own image. A project's list needs your [confirmation](#project-trust), since the build downloads from addresses the repository chose.
- **apt inside a running sandbox** uses the same mirrors, but the gateway does not allow them automatically — add their hosts to [`network.allow`](#network-access) if the agent runs `apt-get` itself.
- **Needs a base image with `/etc/apt/sources.list.d/ubuntu.sources`** (Ubuntu 24.04 does); without it the build fails and says so.

### Docker-in-Docker

Give the agent its own Docker daemon so it can run `docker` and `docker compose` (for example to spin up PostgreSQL or Redis for tests):

```json
{
  "container": { "docker": true }
}
```

Or ad-hoc:

```sh
hole start claude . --with-docker
```

A `docker:dind-rootless` sidecar starts on the internal sandbox network; the agent gets the Docker CLI with the compose and buildx plugins automatically, so `docker build`, `docker buildx build` and `docker compose` all work inside the sandbox. The sidecar image is pinned to an exact digest rather than a moving tag, so the daemon version inside your sandboxes changes only when a Hole release bumps it — never silently under a version you already have.

- **Accessing services**: containers started inside DinD are reachable from the agent at hostname `docker`, not `localhost`. Bind ports to all interfaces (`3307:3306`, not `127.0.0.1:3307:3306`).
- **Workspace bind mounts**: the project is mounted at the same absolute path in both containers, so bind mounts in your compose files resolve correctly.
- **File exclusions** are mirrored onto the sidecar, so a container started inside the sandbox cannot bind-mount a path the agent was meant not to see.
- **Libraries** are mirrored too, at the same paths, so `docker run -v /libs/shared:/x` and compose `volumes:` entries pointing at a library resolve. A `:ro` library stays read-only inside the nested container: the daemon is rootless, and the kernel refuses to lift the read-only flag off a mount inherited into its user namespace. That guarantee is defense-in-depth, not a hard boundary — an escape from the privileged sidecar container lands outside that namespace, where the remount works again.
- **Only `files.include` entries marked `docker: true` are** mounted into the sidecar; a plain entry stays off the privileged container and remains available to the agent as always. See [file inclusions](#file-inclusions) for the object form. Builds are unaffected either way — `docker build` and `buildx` stream the context from the client, so they work with paths the daemon cannot see.
- **Docker Hub must be allowed explicitly**: `network.allow` has to contain `"docker.io"` or `"*.docker.io"`, or the sandbox cannot pull from Hub at all. No other spelling counts — not `index.docker.io`, not `registry-1.docker.io`. Allowing it is a real decision, not a formality: Hub is a platform anyone can publish to, so the whole of it becomes reachable, and the cache reaches it over a channel the gateway does not filter.
  ```json
  { "container": { "docker": true }, "network": { "allow": ["docker.io"] } }
  ```
  Unrestricted mode (`-u`) already allows every host, so it needs no entry.
- **Image cache**: with Hub allowed, Hole attaches a long-lived pull-through cache (`hole-registry`) to the sandbox so repeated pulls do not re-download. It caches **Docker Hub only**. Since the cache is the only Hub path `"docker.io"` opens, a cache that fails to start means no Hub pulls. Hole waits for it to actually come up before the daemon is pointed at it: a cache that exits during startup (its upstream unreachable, most often) is reported with the reason and removed instead of left restarting in the background, and the sandbox starts without one. When the last sandbox exits, the cache container is stopped — never removed — so nothing of Hole's keeps running once `hole list` is empty, and the next start brings the same cached blobs back. To also allow direct pulls through the gateway, allow the endpoints themselves — `["*.docker.io", "*.cloudflare.docker.com"]` covers the registry, auth and the CDN blobs redirect to; if a pull is still denied, run with `-n` and the dump names the host to add.
- **Non-Hub registries**: not cached, and governed exactly like any other host — allow their domains, e.g. `"network": { "allow": ["ghcr.io", "*.githubusercontent.com"] }`.
- **Trust**: a *project's* settings file asking for `container.docker` needs your confirmation, since it adds a privileged container — see [project trust](#project-trust). `--with-docker` and your global settings are your own choice and never prompt.
- **Security**: the daemon runs **rootless** — as an unprivileged user in a user namespace — so a container the agent starts through it, even a `--privileged` one, cannot read the host's disks or files. It has no internet route of its own either; its traffic is filtered by the same gateway. The sidecar *container* is still privileged, because Docker-in-Docker requires it, so this is defense-in-depth rather than a hard boundary: a kernel or container-runtime escape from inside the sidecar could still reach the host. Keep your host's kernel and container runtime patched, and treat "the agent can run Docker" as a larger surface than the rest of the sandbox. If you do not need a real daemon, prefer leaving DinD off.
- **Unprivileged sidecar** (opt-in): set `"dockerRootless": true` and whenever the sidecar runs — through `"docker": true` or `--with-docker` — the sidecar container itself stops being privileged. On its own the option starts nothing, so it can live in your global settings while the sidecar stays off until you pass `--with-docker`. With it on, the sidecar runs as your UID/GID with every capability dropped except `SETUID`/`SETGID`, gets only `/dev/net/tun`, and starts the daemon under rootlesskit with slirp4netns. The price: the container engine's Linux kernel (the VM on macOS) must allow unprivileged user namespaces and `/dev/net/tun`, the sidecar runs with seccomp and AppArmor unconfined and images are stored with the slower, disk-hungry `vfs` driver. `container.memoryLimit`/`memorySwapLimit` keep limiting the agent as before, but `docker run --memory`/`--cpus` inside this sidecar is not enforced. Every prerequisite is checked at start; a missing one stops the sandbox with a named error — there is no fallback to the privileged sidecar. Hooks that need the nested daemon's network namespace run `hole-dockerd-netns` inside the sidecar (`HOLE_DOCKER_ROOTLESS=1` and `HOLE_DOCKER_CONTAINER` are set for hooks and the agent). Details: [unprivileged Docker sidecar](documentation/developer/rootless.md).
  ```json
  { "container": { "docker": true, "dockerRootless": true } }
  ```

### Environment variables

```json
{
  "environment": {
    "MY_VAR": "value",
    "NODE_ENV": "development",
    "PROJECT_PATH": "$PROJECT_PATH",
    "CACHE_DIR": "$HOME/.cache/agent"
  }
}
```

Passed to the agent container and, when enabled, to the DinD sidecar (not to the unprivileged
`dockerRootless` sidecar, which gets no user environment).

`$VAR` and `${VAR}` are resolved from **your** environment when the sandbox starts, so a value can
carry a host variable into the sandbox. `$HOME` is the exception: it becomes the sandbox home, since
that is what a container-side value means. An undefined variable is left as written and warned
about, rather than silently becoming empty.

`hole start --env KEY=VALUE` adds a variable for one start without touching the settings, for
example from a tool that starts Hole:

```sh
hole start claude . --env CLAUDE_CODE_DISABLE_MOUSE_CLICKS=1 --env MODE=ci
```

- It goes exactly where `environment` goes — the agent container and the DinD sidecar (not the
  `dockerRootless` sidecar) — and also into the shell of `-d`.
- It replaces a key of the same name from `environment`; of several `--env` for one key the last
  wins.
- The value is **literal**: no `$VAR` or `$HOME` expansion, since your shell already had its chance
  (`--env 'A=$B'` arrives as `$B`). It may be empty and may contain `=`.
- `KEY` must be letters, digits and `_`, not starting with a digit. The names Hole sets itself are
  rejected: `HOLE_GATEWAY_IP`, `HOLE_SANDBOX_NETWORK`, `HOLE_WORKTREES_DIR`, `HOLE_DOCKER_ROOTLESS`,
  `HOLE_DOCKER_CONTAINER`, `DOCKER_HOST` and `DOCKER_TLS_CERTDIR`. A rejected value stops the start
  before anything is created.
- The values are on the `hole start` command line, which any user of the host can read with `ps`.
  Do not pass secrets this way; put them in `environment` as a `$VAR` reference instead.
- Hole's own host-side handling reads only the `environment` setting. `CLAUDE_CONFIG_DIR` set by
  `--env` changes where Claude looks inside the sandbox, but [MCP servers from your
  host](#mcp-servers-from-your-host) still decides from the setting whether that file already
  comes from the host through `files.include` — so when the two point at different directories it
  may skip the copy, or copy into a file that `files.include` already brings in. Set
  `CLAUDE_CONFIG_DIR` in `environment` instead. [`hole settings resolve`](#machine-readable-settings)
  does not show `--env` values either.

`--env` is available since Hole 2.9.0; older versions reject it with *unknown option '--env'*.

### Agent arguments

Default CLI arguments for an agent:

```json
{
  "agents": {
    "claude": { "args": ["--model", "opus"] }
  }
}
```

Applied only when that agent starts. Arguments you pass after `--` come last, so an ad-hoc flag overrides one from settings. With `-d` they are simply unused.

Configured arguments expand `$VAR` the same way `environment` values do. Arguments given on the command line do not — your shell already had its turn at those, and expanding again would defeat the quoting you used to keep a literal `$`.

> A project's `.hole/settings.json` can therefore inject agent flags. Those flags act inside the sandbox, so they are not gated — the settings that reach your host or widen what is mounted need your confirmation instead, see [project trust](#project-trust).

### Hooks

| Hook | Runs where | When | On failure |
|---|---|---|---|
| `hooks.setupHost` | host | before any Docker work | aborts startup (`cleanupHost` still runs) |
| `hooks.setup` | container, during the image build | when the image is built | aborts the build at the first failing script |
| `hooks.prestart` | container | every start, before the agent CLI | aborts startup |
| `hooks.cleanupHost` | host | during teardown | logged, teardown continues |

```json
{
  "hooks": {
    "setupHost": [{ "script": ".hole/setup-host.sh" }],
    "setup": [{ "script": ".hole/setup.d/*.sh" }],
    "prestart": [{ "script": ".hole/prestart.sh" }],
    "cleanupHost": [{ "script": ".hole/cleanup-host.sh" }]
  }
}
```

Every entry is a literal path or a glob. Matches run in lexicographic order, so `001-`, `002-` prefixes give a predictable sequence. A missing script or a pattern matching nothing is a warning, not an error.

Hooks receive `HOLE_PROJECT_DIR`, `HOLE_PROJECT_NAME`, `HOLE_INSTANCE_NAME`, `HOLE_INSTANCE_ID` and `HOLE_SANDBOX_NETWORK` in their environment.

`cleanupHost` additionally receives `HOLE_IS_LAST_INSTANCE`, `true` when the sandbox being torn down is the only one left. Use it to release host-side infrastructure that all your sandboxes share — a proxy, a tunnel, a database container — without stopping it out from under a sandbox still running in another terminal:

```bash
#!/usr/bin/env bash
# Stop the shared docker proxy, but only once no other sandbox is still using it.

if [[ "${HOLE_IS_LAST_INSTANCE}" == "true" ]]; then
  bash ~/.hole/docker-proxy.sh stop
fi
```

Sandboxes that Hole has already given up on (both their CLI and their watchdog are gone, so the next garbage collection will reclaim them) do not count — otherwise one crashed sandbox would keep your shared resource alive indefinitely. Two sandboxes exiting at the very same moment each still see the other, so neither is told it is last; the resource stays up until the next single exit, which is the harmless way for this to be wrong.

`setupHost`, `cleanupHost` and `setup` in a *project's* settings file need your confirmation before they run — see [project trust](#project-trust).

`hooks.setup` scripts are part of the image identity, so editing one rebuilds the image.

> `cleanupHost` scripts normally run in Hole's detached teardown supervisor, which has **no TTY**. Their output goes to the run log and to their own hook log; interactive scripts are not supported there.

#### Hook logs

Every hook script that runs gets its own log file with its complete output and, as the last line,
how it ended — `exit code: 0`, `exit code: 3`, `killed by signal: SIGTERM`, or `exit code: unknown
(…)` when its end was never seen. The files live next to the run log, in a directory of the same
name (see [Logs](#logs)):

```
~/.hole/logs/run-20261019-101500-claude-4242/
  setup-host-001-proxy.sh.log
  build.log                          # full output of the image builds and compose
  build-setup-001-node.sh.log
  build-setup-002-java.sh.log
  prestart-001-prestart.sh.log
  cleanup-host-001-cleanup-host.sh.log
```

When a hook fails, Hole names the script, its exit code and the path of its log. The directory is
readable only by you (hook output can contain tokens). Some things to know:

- `setupHost` and `cleanupHost` output still reaches the console, but through a pipe: a script that
  tests `[ -t 1 ]` no longer sees a terminal. A background process the script starts (an
  `ssh-agent`, a `kubectl port-forward … &`) inherits that pipe; Hole stops waiting for it two
  seconds after the script exits, and the process's later output is lost — redirect it to a file
  if you need it.
- Setup hooks get a log only when they actually run. When the image already exists or the build
  step is cached, `build.log` says so instead.
- The image builder truncates a step's output at 2 MiB (`BUILDKIT_STEP_LOG_MAX_SIZE`), so a very
  chatty setup hook may lose its last lines and its exit code; its log then ends with `exit code:
  unknown (…)` and Hole warns about it. Whether the build fails is still decided by the hook's real
  exit code.
- Prestart logs are read from the agent container when the sandbox is torn down, up to the moment
  the agent CLI starts — nothing the agent prints reaches them. Colours and redrawn progress bars
  are reduced to plain text. A container log driver that cannot be read back (`none`, `syslog`)
  leaves no prestart logs.

#### Image build progress

While an image builds, Hole shows a compact progress line — the current step and setup hook, and
the elapsed time — and a line per finished setup hook. Without a terminal (CI) it prints one line
per build step instead. The raw build output always goes to `build.log`; to see it on the console
as well, run with `-d`, or set `HOLE_BUILD_PROGRESS=plain` to keep everything else as it is:

```bash
HOLE_BUILD_PROGRESS=plain hole start claude . -r
```

### Profiles

Named overlays for different modes of work, selected at start time:

```json
{
  "network": { "allow": ["api.github.com"] },
  "profiles": {
    "research": {
      "network": { "allow": ["*.wikipedia.org"] }
    },
    "docker": {
      "container": { "docker": true },
      "dependencies": ["make"]
    },
    "research-docker": {
      "extends": ["research", "docker"],
      "agents": { "claude": { "args": ["--model", "opus"] } }
    }
  }
}
```

```sh
hole start claude:research .
hole start claude:research-docker .
```

A profile accepts exactly the same settings as the root (except `profiles` itself), can be defined in either settings file, and can `extends` other profiles — including across files, so a project profile may extend a global one. Names must match `^[a-z0-9][a-z0-9-]*$`.

Merge order: global base → global overlays (parents first) → project base → project overlays. So the project still overrides the global file, and the selected profile is the last word within each.

A profile you ask for that no settings file defines is an **error**, not a silent no-op — Hole lists what each file does define. Profiles only work with `start`.

**Profiles only add; they never take away.** This keeps effective permissions readable, and has two consequences:

1. **Keep the base minimal.** A broad base cannot be narrowed by a profile, so put in the base only what every mode needs and let each profile add the rest.
2. **A mount whose source varies between profiles belongs in each profile**, not in the base. `files.include` is keyed by *host* path, so a base `~/.claude → ~/.claude` and a profile `~/claude-review → ~/.claude` would both survive the merge and target the same container path — which Hole rejects, naming both sources.
3. **A profile restating an include in object form opts it in.** The two forms are different types, so the profile's value overwrites the base's rather than deep-merging — a base `"~/.m2/settings.xml": "~/.m2/settings.xml"` plus a build profile's `{ "path": "~/.m2/settings.xml", "docker": true }` gives that profile, and only that profile, the sidecar mirror. The reverse drops the flag again.

### Configuration examples

#### Run Maven builds and tests

_These can go in the global `~/.hole/settings.json` or a project's `.hole/settings.json`._

**1. Create Maven settings for the agent.** You probably don't want to hand `~/.m2/settings.xml` and its secrets to the agent, so make a separate `~/.m2/agent-settings.xml`. No proxy configuration is needed — the sandbox filters at the network layer, so Maven just works.

If you need toolchains, note the JDK path inside the sandbox depends on the architecture:

```
/usr/lib/jvm/java-17-openjdk-amd64   # x86 (standard Linux, WSL)
/usr/lib/jvm/java-17-openjdk-arm64   # ARM (Apple Silicon)
```

```xml
<!-- ~/.m2/agent-toolchains.xml -->
<?xml version="1.0" encoding="UTF-8"?>
<toolchains>
  <toolchain>
    <type>jdk</type>
    <provides>
      <version>17</version>
      <vendor>openjdk</vendor>
    </provides>
    <configuration>
      <jdkHome>/usr/lib/jvm/java-17-openjdk-arm64</jdkHome>
    </configuration>
  </toolchain>
</toolchains>
```

**2. Mount them and allow the repositories:**

```json
{
  "dependencies": ["openjdk-17-jdk", "maven"],
  "files": {
    "include": {
      "~/.m2/repository": "~/.m2/repository",
      "~/.m2/agent-settings.xml": "~/.m2/settings.xml",
      "~/.m2/agent-toolchains.xml": "~/.m2/toolchains.xml"
    }
  },
  "network": {
    "allow": ["repo.maven.apache.org", "*.apache.org", "nexus.mycompany.internal"]
  }
}
```

If the build also runs Maven inside a container started by the agent, mark those entries `{ "path": "...", "docker": true }` so the [Docker-in-Docker sidecar](#docker-in-docker) can bind-mount them too — see [file inclusions](#file-inclusions).

#### Node project with a private registry

```json
{
  "dependencies": ["nodejs", "npm"],
  "files": {
    "include": { "~/.npmrc": "~/.npmrc" },
    "exclude": [".env", ".env.*", "node_modules"]
  },
  "network": {
    "allow": ["registry.npmjs.org", "*.npmjs.org", "npm.mycompany.internal"]
  }
}
```

#### Reaching a database on your host

Make sure the database listens on `0.0.0.0` rather than `127.0.0.1` (see [Host gateway domains](#host-gateway-domains)), then:

```json
{
  "network": {
    "hostGatewayDomains": ["host.internal:5432"]
  }
}
```

Then connect to `host.internal:5432` from inside the sandbox.

## Logs

| Path | Contents |
|---|---|
| `~/.hole/logs/run-<date>-<agent>-<pid>.log` | per-run debug log: every runtime command, timings, teardown detail (kept ~7 days) |
| `~/.hole/logs/run-<date>-<agent>-<pid>/` | that run's [hook logs](#hook-logs) and `build.log` (kept ~7 days) |
| `~/.hole/logs/<project>/network-access-<agent>-<id>.log` | the `-n` dump of resolved and refused domains |
| `~/.hole/instances/` | one file per running sandbox, powering `hole list` |
| `~/.hole/trust.json` | which projects' settings you accepted, see [project trust](#project-trust) |

Run with `-d` to see debug output on the console as well.

## Projects using Hole

- [Jetbrains IDE plugin for Hole](https://github.com/lukashornych/jetbrains-ide-hole-plugin)

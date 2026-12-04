#!/bin/bash
# Runs at every sandbox start (see on-start.sh in documentation/developer/agents.md). Merges the
# MCP servers Hole selected from the host's ~/.claude.json (agents.claude.hostConfig) into the file
# the sandbox's Claude reads. Hole mounts the patch only when there is something to copy.
#
# Writes `warn: …` / `error: …` lines to $HOLE_AGENT_REPORT for Hole to print, never file content.
# The umask is this process's own, so it does not reach the agent.
set -uo pipefail
umask 077

data_dir="${HOLE_AGENT_DATA:-}"
report="${HOLE_AGENT_REPORT:-/dev/null}"
rootfs=/

# The gate is the directory, not the patch: under a runtime that maps bind-mount ownership
# differently the 0700 directory cannot be listed, and a file test would skip the merge silently.
[[ -n "${data_dir}" && -d "${data_dir}" ]] || exit 0

patch="${data_dir}/patch.json"
target="${CLAUDE_CONFIG_DIR:-${HOME}}/.claude.json"
dir="$(dirname -- "${target}")"

fail() {
  echo "error: MCP servers from the host could not be merged into ${target}: $1" >>"${report}"
  echo "ERROR: MCP servers from the host could not be merged into ${target}: $1" >&2
  exit 1
}

# A config directory on a mount — the user's own host directory, in practice — is never written:
# it already holds the host's servers, and Hole never writes to the host's Claude configuration.
# Checked on the nearest existing ancestor, before anything is created, and through symlinks
# (-L): a link to a mounted directory is that mount.
probe="${dir}"
while [[ ! -e "${probe}" ]]; do probe="$(dirname -- "${probe}")"; done
if [[ "$(stat -L -c %d -- "${probe}")" != "$(stat -L -c %d -- "${rootfs}")" ]]; then
  echo "warn: agents.claude.hostConfig: MCP servers not merged — Claude's configuration directory in the" \
    "sandbox lies on a mount (${probe}), and Hole does not write there" >>"${report}"
  exit 0
fi

# The file itself can be a link (a setup hook pointing it into a persisted directory) or a
# single-file mount; renaming over either would break it, so neither is written.
if [[ -L "${target}" ]] || { [[ -e "${target}" ]] &&
  [[ "$(stat -L -c %d -- "${target}")" != "$(stat -L -c %d -- "${rootfs}")" ]]; }; then
  echo "warn: agents.claude.hostConfig: MCP servers not merged — ${target} is a link or a mount in the" \
    "sandbox, and Hole does not write through it" >>"${report}"
  exit 0
fi

# The patch is 0600 because it carries tokens; a runtime that remaps bind-mount ownership can
# leave it unreadable to the sandbox user, and the image has passwordless sudo.
reader=(cat --)
[[ -r "${patch}" ]] || reader=(sudo -n cat --)
"${reader[@]}" "${patch}" >/dev/null 2>&1 || fail "cannot read ${patch}"

mkdir -p -- "${dir}" 2>/dev/null || fail "cannot create ${dir}"
inputs=()
[[ -e "${target}" ]] && inputs=("${target}")

# `+` per server name, not the recursive `*`: a host entry replaces a same-named one whole
# instead of blending two definitions. Every other key of the file keeps its value.
tmp="${target}.hole-tmp"
{ : >"${tmp}"; } 2>/dev/null || fail "cannot write to ${dir}"
rc=0
jq -n --slurpfile patch <("${reader[@]}" "${patch}" 2>/dev/null) '
  if ($patch | length) != 1 then error("unreadable patch") else . end
  | ([inputs] | .[0] // {}) as $doc
  | $patch[0] as $p
  | $doc
  | if ($p.mcpServers // {}) != {} then .mcpServers = ((.mcpServers // {}) + $p.mcpServers) else . end
  | reduce (($p.projects // {}) | to_entries[]) as $e (.;
      .projects[$e.key].mcpServers = ((.projects[$e.key].mcpServers // {}) + ($e.value.mcpServers // {})))
' ${inputs[@]+"${inputs[@]}"} </dev/null >"${tmp}" 2>/dev/null || rc=$?
if [[ "${rc}" -ne 0 ]]; then
  rm -f -- "${tmp}"
  fail "jq exited with ${rc}"
fi
if ! { chmod 600 -- "${tmp}" && mv -f -- "${tmp}" "${target}"; } 2>/dev/null; then
  rm -f -- "${tmp}"
  fail "cannot replace ${target}"
fi

#!/bin/bash
set -euo pipefail

# Route all egress through the filtering gateway. The sandbox network is internal, so a
# missing or broken route can only cut this container off — it can never widen access.
if [[ -n "${HOLE_GATEWAY_IP:-}" ]]; then
  if ! sudo ip route replace default via "${HOLE_GATEWAY_IP}" 2>/dev/null; then
    echo "WARNING: could not point the default route at the gateway (${HOLE_GATEWAY_IP}); network access may fail" >&2
  fi
fi

# Run the enabled agents' own on-start.sh scripts (optional, per agent plugin; the image build
# installs them as /opt/hole/agent-start/<agent>.sh). Each gets the runtime data Hole mounted for
# its agent, if any, and a report file Hole reads after the start. Before the prestart hooks, so a
# hook sees what they set up; the first failing script ends the container, and its marker carries
# the reason for a container that is gone before Hole can read the report.
agent_start_scripts=/opt/hole/agent-start
agent_start_state=/tmp/hole-agent-start
agent_data_root=/tmp/hole-agent-data
if compgen -G "${agent_start_scripts}/*.sh" >/dev/null; then
  mkdir -p "${agent_start_state}"
  for script in "${agent_start_scripts}"/*.sh; do
    agent="$(basename "${script}" .sh)"
    report="${agent_start_state}/${agent}.report"
    : >"${report}"
    set +e
    HOLE_AGENT_DATA="${agent_data_root}/${agent}" HOLE_AGENT_REPORT="${report}" "${script}"
    rc=$?
    set -e
    # Written whole and renamed, so Hole never reads a result that exists but is still empty.
    echo "exit=${rc}" >"${agent_start_state}/${agent}.result.tmp"
    mv -f "${agent_start_state}/${agent}.result.tmp" "${agent_start_state}/${agent}.result"
    if [[ "${rc}" -ne 0 ]]; then
      reason="$(sed -n 's/^error: //p' "${report}" 2>/dev/null | tail -n 1 || true)"
      echo "::hole-agent-start failed ${agent}: ${reason:-exit code ${rc}}::"
      exit "${rc}"
    fi
  done
fi

# Execute prestart hook scripts (if any are mounted). The markers let Hole extract one log per
# script from the container log; the first failing script ends the container with its code.
if [[ -d /tmp/prestart-scripts ]]; then
  for script in /tmp/prestart-scripts/*; do
    [[ -f "${script}" ]] || continue
    [[ "${script}" == *.gitkeep ]] && continue
    name="$(basename "${script}")"
    echo "::hole-hook-begin prestart ${name}::"
    set +e
    "${script}"
    rc=$?
    set -e
    echo "::hole-hook-end prestart ${name} exit=${rc}::"
    [[ "${rc}" -eq 0 ]] || exit "${rc}"
  done
fi

echo "Starting agent CLI..."
exec "$@"

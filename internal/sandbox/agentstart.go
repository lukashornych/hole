package sandbox

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/engine"
	"github.com/lukashornych/hole/v2/internal/logging"
)

// The entrypoint runs each enabled agent's on-start.sh before the prestart hooks. These are the
// paths and the marker it shares with Hole.
const (
	// agentDataRoot holds, per agent, the runtime data Hole mounted for its on-start.sh.
	agentDataRoot = "/tmp/hole-agent-data"
	// agentStartState holds `<agent>.result` (`exit=<code>`) and `<agent>.report` (`warn: …` and
	// `error: …` lines the script wrote) once the script ran.
	agentStartState = "/tmp/hole-agent-start"
	// agentStartMarker prefixes the line the entrypoint prints when a script failed:
	// `::hole-agent-start failed <agent>: <reason>::`. It lets Hole diagnose a container that has
	// already exited.
	agentStartMarker = "::hole-agent-start failed "
	// agentStartWait bounds how long the post-start check waits for every script to finish, from
	// the moment the agent service is up. It returns as soon as they have; exceeding it fails the
	// start, which the plugin contract states.
	agentStartWait = 10 * time.Second
)

// agentDataMount is where an agent's runtime data directory is mounted in the agent container.
func agentDataMount(agent string) string {
	return path.Join(agentDataRoot, agent)
}

// agentDataBinds renders the read-only binds of the agents' runtime data directories, in agent
// order. They go on the agent container only: the data is the agent's, and may carry secrets.
func agentDataBinds(dirs map[string]string) []string {
	var binds []string
	for _, agent := range config.SortedKeys(dirs) {
		binds = append(binds, dirs[agent]+":"+agentDataMount(agent)+":ro")
	}
	return binds
}

// startScriptAgents names the enabled agents that ship an on-start.sh, in the order the
// entrypoint runs them.
func startScriptAgents(enabledAgents []*agents.Agent) ([]string, error) {
	var names []string
	for _, agent := range enabledAgents {
		script, err := agent.OnStartScript()
		if err != nil {
			return nil, err
		}
		if script != nil {
			names = append(names, agent.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// agentStartOutcomeScript prints `pending` until every named agent's script has run, then per
// agent a `::agent <name>` header, its `exit=<code>` line and its report with every line prefixed
// by `| `, so nothing a script writes can pass for a header or an exit code.
const agentStartOutcomeScript = `for a; do [ -s "` + agentStartState + `/$a.result" ] || { echo pending; exit 0; }; done; ` +
	`for a; do echo "::agent $a"; cat "` + agentStartState + `/$a.result"; ` +
	`sed 's/^/| /' "` + agentStartState + `/$a.report" 2>/dev/null; done`

// checkAgentStart reads the outcome of the agents' on-start.sh scripts once the agent container is
// up, prints the warnings they reported, and returns an error when one failed or, while the
// container runs, they never all reported. One exec, however many agents.
func checkAgentStart(containerEngine *engine.Engine, container string, agentNames []string) error {
	if len(agentNames) == 0 {
		return nil
	}
	args := append([]string{"sh", "-c", agentStartOutcomeScript, "sh"}, agentNames...)
	deadline := time.Now().Add(agentStartWait)
	for {
		output, err := containerEngine.Exec(container, args...)
		if err != nil {
			if containerEngine.ContainerRunning(container) {
				return fmt.Errorf("check the agents' on-start.sh in %s: %w", container, err)
			}
			return agentStartFailureFromLog(containerEngine, container)
		}
		if strings.TrimSpace(output) != "pending" {
			return interpretAgentStart(output)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the agents' on-start.sh scripts reported no outcome in %s within %s",
				container, agentStartWait)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// interpretAgentStart reads the per-agent sections, logs the warnings and turns the first failure
// into an error carrying that script's last `error:` line. The exit code is only ever the line
// right after a header.
func interpretAgentStart(output string) error {
	var failure error
	agent, code, reason := "", "", ""
	expectCode := false
	finish := func() {
		if agent == "" || failure != nil || code == "0" {
			return
		}
		if reason == "" {
			reason = "exit code " + code
		}
		failure = agentStartError(agent, reason)
	}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		switch {
		case strings.HasPrefix(line, "::agent "):
			finish()
			agent, code, reason, expectCode = strings.TrimPrefix(line, "::agent "), "", "", true
			continue
		case expectCode:
			code = strings.TrimPrefix(line, "exit=")
		case strings.HasPrefix(line, "| warn: "):
			logging.Warn("%s", strings.TrimPrefix(line, "| warn: "))
		case strings.HasPrefix(line, "| error: "):
			reason = strings.TrimPrefix(line, "| error: ")
		}
		expectCode = false
	}
	finish()
	return failure
}

func agentStartError(agent, reason string) error {
	return fmt.Errorf("the %s agent's on-start.sh failed: %s", agent, reason)
}

// agentStartFailureFromLog diagnoses a container that exited before the outcome could be read: a
// failing script ends it within milliseconds of `up`. An exit without the marker is not a
// script's failure and is left to the paths that report it.
func agentStartFailureFromLog(containerEngine *engine.Engine, container string) error {
	var failure error
	_ = containerEngine.ContainerLogLines(container, func(line string) bool {
		if agent, reason, found := agentStartFailureReason(line); found {
			failure = agentStartError(agent, reason)
			return false
		}
		// The start scripts run before the prestart hooks and the agent, so whatever those print
		// can never be the marker.
		normalized := normalizeTerminalLine(line)
		return normalized != agentStartLine && !strings.HasPrefix(normalized, "::hole-hook-begin ")
	})
	if failure == nil {
		logging.Debug("%s is no longer running; skipping the on-start.sh check", container)
	}
	return failure
}

// agentStartFailureReason extracts the agent and the reason from the entrypoint's failure marker.
// Lines from a TTY carry carriage returns and escapes, so they are normalized first.
func agentStartFailureReason(line string) (agent, reason string, found bool) {
	line = normalizeTerminalLine(line)
	index := strings.Index(line, agentStartMarker)
	if index < 0 {
		return "", "", false
	}
	rest, ok := strings.CutSuffix(line[index+len(agentStartMarker):], "::")
	if !ok {
		return "", "", false
	}
	agent, reason, ok = strings.Cut(rest, ": ")
	return agent, reason, ok
}

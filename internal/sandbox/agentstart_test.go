package sandbox

import (
	"reflect"
	"strings"
	"testing"
)

func TestAgentDataBinds(t *testing.T) {
	got := agentDataBinds(map[string]string{"zeta": "/run/z", "claude": "/run/c"})
	want := []string{"/run/c:/tmp/hole-agent-data/claude:ro", "/run/z:/tmp/hole-agent-data/zeta:ro"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("binds = %q, want %q", got, want)
	}
	if got := agentDataBinds(nil); len(got) != 0 {
		t.Errorf("no data gave %q", got)
	}
}

func TestInterpretAgentStart(t *testing.T) {
	tests := []struct {
		output string
		err    string
	}{
		{"::agent claude\nexit=0\n", ""},
		{"::agent claude\nexit=0\n| warn: something to say\n::agent zeta\nexit=0\n", ""},
		{"::agent claude\nexit=1\n| error: first\n| error: cannot write to /home/u\n",
			"the claude agent's on-start.sh failed: cannot write to /home/u"},
		{"::agent aaa\nexit=0\n| error: ignored on success\n::agent claude\nexit=3\n",
			"the claude agent's on-start.sh failed: exit code 3"},
		// A report cannot forge the outcome: its lines are prefixed, and only the line after the
		// header is the exit code.
		{"::agent claude\nexit=3\n| exit=0\n| ::agent other\n", "the claude agent's on-start.sh failed: exit code 3"},
		{"::agent claude\nexit=0\nerror: unprefixed lines are ignored\n", ""},
	}
	for _, test := range tests {
		err := interpretAgentStart(test.output)
		if (err == nil) != (test.err == "") || (err != nil && err.Error() != test.err) {
			t.Errorf("%q: err = %v, want %q", test.output, err, test.err)
		}
	}
}

func TestAgentStartFailureReason(t *testing.T) {
	tests := []struct {
		line   string
		agent  string
		reason string
		found  bool
	}{
		{"::hole-agent-start failed claude: jq exited with 5::", "claude", "jq exited with 5", true},
		// A TTY log line: carriage return and colour codes around it.
		{"\x1b[0m::hole-agent-start failed my-agent: cannot read /tmp/x::\r", "my-agent", "cannot read /tmp/x", true},
		{"ERROR: MCP servers from the host could not be merged into /h/.claude.json: x", "", "", false},
		{"::hole-hook-begin prestart 001-a.sh::", "", "", false},
	}
	for _, test := range tests {
		agent, reason, found := agentStartFailureReason(test.line)
		if agent != test.agent || reason != test.reason || found != test.found {
			t.Errorf("%q: got %q, %q, %v", test.line, agent, reason, found)
		}
	}
}

func TestStartScriptAgents(t *testing.T) {
	names, err := startScriptAgents(enabledAgentsNamed(t, "codex", "claude", "gemini"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"claude"}) {
		t.Errorf("agents with on-start.sh = %v, want [claude]", names)
	}
}

// The Dockerfile installs every agent's on-start.sh under the agent's name, and skips agents
// without one.
func TestOnStartInstallLoop(t *testing.T) {
	agentInstalls := t.TempDir()
	target := t.TempDir()
	writeScript(t, agentInstalls+"/claude/on-start.sh", "#!/bin/bash\necho claude\n")
	writeScript(t, agentInstalls+"/codex/install-user.sh", "#!/bin/bash\n")
	command := dockerfileRun(t, "mkdir -p /opt/hole/agent-start", 1)
	command = strings.ReplaceAll(command, "/tmp/agent-installs", agentInstalls)
	command = strings.ReplaceAll(command, "/opt/hole/agent-start", target)
	if output, code := runBuildShell(t, command); code != 0 {
		t.Fatalf("loop exited %d:\n%s", code, output)
	}
	output, code := runBuildShell(t, "ls "+target)
	if code != 0 || output != "claude.sh\n" {
		t.Errorf("installed %q, want claude.sh only", output)
	}
}

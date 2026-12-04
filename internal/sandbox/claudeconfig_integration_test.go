//go:build integration

package sandbox

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/assets"
	"github.com/lukashornych/hole/v2/internal/claudeconfig"
)

// claudeConfigTestImages are the official bash image (alpine, multi-arch) and an alpine image with
// jq, whose binary and its one library are copied over, so the build downloads no packages.
const (
	claudeConfigBashImage = "bash:5.2"
	claudeConfigJqImage   = "imega/jq:latest"
)

// buildClaudeConfigImage builds a minimal image that runs the real entrypoint.sh as a non-root
// user, with the patch in place the way the read-only mount puts it (0700 directory, 0600 file).
// The patch is copied in rather than bind-mounted: the integration suite runs against daemons
// that do not share the test machine's disk. Whether a bind mount is readable is therefore a
// manual check on the host.
func buildClaudeConfigImage(t *testing.T) string {
	t.Helper()
	containerEngine := testEngine(t)
	for _, image := range []string{claudeConfigBashImage, claudeConfigJqImage} {
		if err := containerEngine.RunQuiet("pull", image); err != nil {
			t.Skipf("cannot pull %s: %v", image, err)
		}
	}
	contextDir := t.TempDir()
	entrypoint, err := fs.ReadFile(assets.Agents(), "entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	onStart, err := fs.ReadFile(assets.Agents(), "claude/on-start.sh")
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"entrypoint.sh": string(entrypoint),
		"on-start.sh":   string(onStart),
		"claude.json":   bakedClaudeJSON,
		"patch.json":    claudePatch,
		"Dockerfile": "FROM " + claudeConfigJqImage + " AS jq\n" +
			"FROM " + claudeConfigBashImage + "\n" +
			"COPY --from=jq /usr/bin/jq /usr/local/bin/jq\n" +
			"COPY --from=jq /usr/lib/libonig.so.5 /usr/lib/libonig.so.5\n" +
			// The entrypoint's shebang names /bin/bash; this image keeps bash in /usr/local/bin.
			"RUN ln -s /usr/local/bin/bash /bin/bash && adduser -D -h /home/agent agent\n" +
			"COPY entrypoint.sh /entrypoint.sh\n" +
			"COPY claude.json /home/agent/.claude.json\n" +
			"COPY on-start.sh /opt/hole/agent-start/claude.sh\n" +
			"COPY patch.json /tmp/hole-agent-data/claude/patch.json\n" +
			"RUN chmod 755 /entrypoint.sh /opt/hole/agent-start/claude.sh && " +
			"chown -R agent /home/agent /tmp/hole-agent-data/claude && " +
			"chmod 700 /tmp/hole-agent-data/claude && chmod 600 /tmp/hole-agent-data/claude/patch.json\n" +
			"USER agent\n" +
			"ENV HOME=/home/agent\n" +
			"WORKDIR /home/agent\n" +
			"ENTRYPOINT [\"/entrypoint.sh\"]\n",
	} {
		if err := os.WriteFile(filepath.Join(contextDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reference := "hole-sandbox-itest/claudeconfig:latest"
	t.Cleanup(func() { _ = containerEngine.ImageRemove(reference) })
	if err := containerEngine.ImageBuild(contextDir, "Dockerfile", reference, nil, false); err != nil {
		t.Fatalf("ImageBuild: %v", err)
	}
	return reference
}

// The merge on a real container filesystem, by a non-root user: the guard sees the home on the
// root filesystem, the rename replaces the baked file, and the post-start check reads the
// outcome and probes the stdio commands.
func TestClaudeHostConfigMergeInAContainer(t *testing.T) {
	containerEngine := testEngine(t)
	reference := buildClaudeConfigImage(t)

	output, err := containerEngine.RunThrowaway("hole-sandbox-itest-00000000-claudeconfig", reference,
		"/entrypoint.sh", "sh", "-c", "cat /tmp/hole-agent-start/claude.result /tmp/hole-agent-start/claude.report; stat -c %a \"$HOME/.claude.json\"; cat \"$HOME/.claude.json\"")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, output)
	}
	output = strings.TrimPrefix(output, agentStartLine+"\n")
	lines := strings.SplitN(output, "\n", 3)
	if len(lines) != 3 || lines[0] != "exit=0" || lines[1] != "600" {
		t.Fatalf("output = %q, want exit=0, an empty report, 600 and the file", output)
	}
	var merged map[string]any
	if err := json.Unmarshal([]byte(lines[2]), &merged); err != nil {
		t.Fatalf("merged file is not JSON: %v\n%s", err, lines[2])
	}
	servers := merged["mcpServers"].(map[string]any)
	if !reflect.DeepEqual(servers["jira"], map[string]any{"type": "http", "url": "https://jira.example.com/mcp"}) {
		t.Errorf("jira = %v, want the host definition", servers["jira"])
	}
	if merged["hasCompletedOnboarding"] != true {
		t.Error("the baked flags were lost")
	}

	container := "hole-sandbox-itest-00000000-claudeconfig-run"
	if err := containerEngine.RunQuiet("run", "-d", "--name", container, "--network", "none", reference, "sleep", "60"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		_ = containerEngine.ContainerStop(container)
		_ = containerEngine.ContainerRemove(container)
	})
	probe := claudeConfigProbe{mounted: true, stdio: []claudeconfig.Server{
		{Name: "present", Type: claudeconfig.TypeStdio, Command: "jq"},
		{Name: "absent", Type: claudeconfig.TypeStdio, Command: "no-such-mcp-command"},
	}}
	if err := checkAgentStart(containerEngine, container, []string{"claude"}); err != nil {
		t.Fatalf("checkAgentStart: %v", err)
	}
	checkClaudeHostConfig(containerEngine, container, probe)
	probeOutput, err := containerEngine.Exec(container, "bash", "-c", missingCommandScript, "bash", "jq", "no-such-mcp-command")
	if err != nil {
		t.Fatal(err)
	}
	if got := missingCommandWarnings(probe.stdio, probeOutput); len(got) != 1 || !strings.Contains(got[0], "'absent'") {
		t.Errorf("missing command warnings = %q, want only 'absent'", got)
	}
}

// A failed merge ends the container before the agent command; the check finds the reason in the
// log of the exited container.
func TestClaudeHostConfigFailureIsReadFromTheLog(t *testing.T) {
	containerEngine := testEngine(t)
	reference := buildClaudeConfigImage(t)

	container := "hole-sandbox-itest-00000000-claudeconfig-fail"
	// A config directory the non-root user cannot create.
	if err := containerEngine.RunQuiet("run", "-d", "--name", container, "--network", "none",
		"-e", "CLAUDE_CONFIG_DIR=/root-owned/claude", reference, "sleep", "60"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = containerEngine.ContainerRemove(container) })
	// Whether the check catches the container still running (the result file) or already gone
	// (the log marker), the reason is the same.
	err := checkAgentStart(containerEngine, container, []string{"claude"})
	if err == nil || !strings.Contains(err.Error(), "on-start.sh failed: MCP servers from the host could not be merged") ||
		!strings.Contains(err.Error(), "cannot create /root-owned/claude") {
		var log []string
		_ = containerEngine.ContainerLogLines(container, func(line string) bool { log = append(log, line); return true })
		t.Errorf("err = %v, want the merge failure; running=%v, log:\n%s", err,
			containerEngine.ContainerRunning(container), strings.Join(log, "\n"))
	}
}

// A config directory on another mount — a tmpfs here, the user's host directory in practice — is
// never written; the start goes on.
func TestClaudeHostConfigSkipsAMountedConfigDirectory(t *testing.T) {
	containerEngine := testEngine(t)
	reference := buildClaudeConfigImage(t)

	container := "hole-sandbox-itest-00000000-claudeconfig-mount"
	if err := containerEngine.RunQuiet("run", "-d", "--name", container, "--network", "none",
		"--tmpfs", "/home/agent/cfg:mode=1777", "-e", "CLAUDE_CONFIG_DIR=/home/agent/cfg", reference, "sleep", "60"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		_ = containerEngine.ContainerStop(container)
		_ = containerEngine.ContainerRemove(container)
	})
	if err := checkAgentStart(containerEngine, container, []string{"claude"}); err != nil {
		t.Fatalf("checkAgentStart: %v", err)
	}
	output, err := containerEngine.Exec(container, "sh", "-c",
		"cat /tmp/hole-agent-start/claude.result /tmp/hole-agent-start/claude.report; ls -A /home/agent/cfg")
	if err != nil {
		t.Fatal(err)
	}
	if want := "exit=0\nwarn: agents.claude.hostConfig: MCP servers not merged — Claude's configuration directory in " +
		"the sandbox lies on a mount (/home/agent/cfg), and Hole does not write there\n"; output != want {
		t.Errorf("output = %q, want %q (and nothing written into the mount)", output, want)
	}
}

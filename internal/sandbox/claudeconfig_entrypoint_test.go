package sandbox

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/assets"
)

// bakedClaudeJSON is what install-user.sh writes into the image, plus a server a setup hook
// registered and a project entry with keys of its own.
const bakedClaudeJSON = `{
  "bypassPermissionsModeAccepted": true,
  "hasCompletedOnboarding": true,
  "mcpServers": {"jira": {"type": "stdio", "command": "old-jira", "env": {"A": "1"}}, "baked": {"type": "stdio", "command": "baked"}},
  "projects": {
    "/": {"hasTrustDialogAccepted": true},
    "/work/app": {"allowedTools": ["Bash"], "mcpServers": {"kept": {"type": "stdio", "command": "kept"}}}
  }
}`

const claudePatch = `{"mcpServers":{"jira":{"type":"http","url":"https://jira.example.com/mcp"}},` +
	`"projects":{"/work/app":{"mcpServers":{"db":{"type":"stdio","command":"db-mcp"}}},"/work/main":{"mcpServers":{"db":{"type":"stdio","command":"db-mcp"}}}}}`

// entrypointRun is one run of the embedded entrypoint.sh against temporary paths, with the
// embedded claude on-start.sh installed the way the image build installs it.
type entrypointRun struct {
	t          *testing.T
	root       string
	home       string
	agentStart string
	state      string
	dataRoot   string
	patchDir   string
	prestart   string
	agentRan   string
	hookRan    string
	rootfs     string
	configDir  string
}

func newEntrypointRun(t *testing.T) *entrypointRun {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	if out, err := exec.Command("stat", "-c", "%d", "/").Output(); err != nil || len(out) == 0 {
		t.Skip("GNU stat is not available")
	}
	root := t.TempDir()
	run := &entrypointRun{
		t:          t,
		root:       root,
		home:       filepath.Join(root, "home"),
		agentStart: filepath.Join(root, "agent-start"),
		state:      filepath.Join(root, "agent-start-state"),
		dataRoot:   filepath.Join(root, "agent-data"),
		patchDir:   filepath.Join(root, "agent-data", "claude"),
		prestart:   filepath.Join(root, "prestart-scripts"),
		agentRan:   filepath.Join(root, "agent-ran"),
		hookRan:    filepath.Join(root, "hook-ran"),
		rootfs:     root,
	}
	for _, dir := range []string{run.home, run.agentStart, run.patchDir, run.prestart} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeScript(t, filepath.Join(run.prestart, "001-hook.sh"), "#!/bin/bash\ntouch '"+run.hookRan+"'\n")
	run.writePatch(claudePatch)
	return run
}

func (r *entrypointRun) writePatch(content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.patchDir, "patch.json"), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *entrypointRun) target() string {
	if r.configDir != "" {
		return filepath.Join(r.configDir, ".claude.json")
	}
	return filepath.Join(r.home, ".claude.json")
}

// replaceAll applies replacements to an embedded script, failing when one no longer matches.
func (r *entrypointRun) replaceAll(script string, replacements [][2]string) string {
	r.t.Helper()
	for _, replacement := range replacements {
		if !strings.Contains(script, replacement[0]) {
			r.t.Fatalf("script no longer contains %q", replacement[0])
		}
		script = strings.ReplaceAll(script, replacement[0], replacement[1])
	}
	return script
}

// exec runs the entrypoint with the agent command `touch <agentRan>`.
func (r *entrypointRun) exec() (string, int) {
	r.t.Helper()
	onStart, err := fs.ReadFile(assets.Agents(), "claude/on-start.sh")
	if err != nil {
		r.t.Fatal(err)
	}
	writeScript(r.t, filepath.Join(r.agentStart, "claude.sh"),
		r.replaceAll(string(onStart), [][2]string{{"\nrootfs=/\n", "\nrootfs=" + r.rootfs + "\n"}}))

	data, err := fs.ReadFile(assets.Agents(), "entrypoint.sh")
	if err != nil {
		r.t.Fatal(err)
	}
	script := r.replaceAll(string(data), [][2]string{
		{"/opt/hole/agent-start", r.agentStart},
		{"/tmp/hole-agent-start", r.state},
		{"/tmp/hole-agent-data", r.dataRoot},
		{"/tmp/prestart-scripts", r.prestart},
	})
	path := filepath.Join(r.root, "entrypoint.sh")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command("bash", path, "touch", r.agentRan)
	cmd.Env = []string{"HOME=" + r.home, "PATH=" + os.Getenv("PATH")}
	if r.configDir != "" {
		cmd.Env = append(cmd.Env, "CLAUDE_CONFIG_DIR="+r.configDir)
	}
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(output), exitErr.ExitCode()
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return string(output), 0
}

// result is claude's `exit=<code>` line followed by its report, as the post-start check reads it.
func (r *entrypointRun) result() string {
	r.t.Helper()
	exit, err := os.ReadFile(filepath.Join(r.state, "claude.result"))
	if err != nil {
		r.t.Fatalf("no result file: %v", err)
	}
	report, _ := os.ReadFile(filepath.Join(r.state, "claude.report"))
	return strings.TrimSpace(string(exit) + string(report))
}

func (r *entrypointRun) ran(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("%s is not valid JSON: %v\n%s", path, err, data)
	}
	return document
}

func mustJSON(t *testing.T, raw string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestEntrypointMergesHostMCPServers(t *testing.T) {
	run := newEntrypointRun(t)
	if err := os.WriteFile(run.target(), []byte(bakedClaudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	output, code := run.exec()
	if code != 0 {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	if got := run.result(); got != "exit=0" {
		t.Errorf("result = %q, want exit=0 and an empty report", got)
	}
	if !run.ran(run.agentRan) || !run.ran(run.hookRan) {
		t.Error("the prestart hook or the agent command did not run")
	}

	want := mustJSON(t, `{
	  "bypassPermissionsModeAccepted": true,
	  "hasCompletedOnboarding": true,
	  "mcpServers": {"jira": {"type": "http", "url": "https://jira.example.com/mcp"}, "baked": {"type": "stdio", "command": "baked"}},
	  "projects": {
	    "/": {"hasTrustDialogAccepted": true},
	    "/work/app": {"allowedTools": ["Bash"], "mcpServers": {"kept": {"type": "stdio", "command": "kept"}, "db": {"type": "stdio", "command": "db-mcp"}}},
	    "/work/main": {"mcpServers": {"db": {"type": "stdio", "command": "db-mcp"}}}
	  }
	}`)
	if got := readJSON(t, run.target()); !reflect.DeepEqual(any(got), want) {
		gotJSON, _ := json.Marshal(got)
		t.Errorf("merged file = %s", gotJSON)
	}
	info, err := os.Stat(run.target())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("merged file mode = %v, want 0600", info.Mode().Perm())
	}
	if _, err := os.Stat(run.target() + ".hole-tmp"); err == nil {
		t.Error("the temporary file was left behind")
	}

	// The merge is a pure function of the file and the patch.
	first, _ := os.ReadFile(run.target())
	if output, code := run.exec(); code != 0 {
		t.Fatalf("second run exited %d:\n%s", code, output)
	}
	second, _ := os.ReadFile(run.target())
	if string(first) != string(second) {
		t.Errorf("second run changed the file:\n%s\n%s", first, second)
	}
}

func TestEntrypointWithoutPatchDirectoryLeavesTheFileAlone(t *testing.T) {
	run := newEntrypointRun(t)
	if err := os.RemoveAll(run.patchDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(run.target(), []byte(bakedClaudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if output, code := run.exec(); code != 0 || !run.ran(run.agentRan) {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	if data, _ := os.ReadFile(run.target()); string(data) != bakedClaudeJSON {
		t.Errorf("the file changed without a patch:\n%s", data)
	}
	// The script still runs — it is installed — and does nothing without its data.
	if got := run.result(); got != "exit=0" {
		t.Errorf("result = %q, want exit=0 and an empty report", got)
	}
}

func TestEntrypointFollowsClaudeConfigDir(t *testing.T) {
	run := newEntrypointRun(t)
	if err := os.WriteFile(filepath.Join(run.home, ".claude.json"), []byte(bakedClaudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	run.configDir = filepath.Join(run.root, "config", "claude")

	if output, code := run.exec(); code != 0 {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	if data, _ := os.ReadFile(filepath.Join(run.home, ".claude.json")); string(data) != bakedClaudeJSON {
		t.Error("~/.claude.json changed although CLAUDE_CONFIG_DIR is set")
	}
	// No seeding from the baked file: only the servers.
	if got := readJSON(t, run.target()); !reflect.DeepEqual(any(got), mustJSON(t, claudePatch)) {
		gotJSON, _ := json.Marshal(got)
		t.Errorf("created file = %s", gotJSON)
	}
	for path, want := range map[string]os.FileMode{run.configDir: 0o700, run.target(): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
		}
	}
}

// A config directory on another filesystem is a mount — from the host, in practice — and Hole
// never writes the host's Claude configuration. /proc stands in for the mount: it is on a
// different device than the temporary directory.
func TestEntrypointSkipsATargetOnAMount(t *testing.T) {
	run := newEntrypointRun(t)
	run.rootfs = "/proc"
	if err := os.WriteFile(run.target(), []byte(bakedClaudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	output, code := run.exec()
	if code != 0 || !run.ran(run.agentRan) {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	if got := run.result(); !strings.HasPrefix(got, "exit=0\nwarn: ") || !strings.Contains(got, "lies on a mount ("+run.home+")") {
		t.Errorf("result = %q", got)
	}
	if data, _ := os.ReadFile(run.target()); string(data) != bakedClaudeJSON {
		t.Error("a file on a mount was written")
	}
}

// A symlink to a mounted directory is that mount: the device check follows links.
func TestEntrypointSkipsASymlinkToAMount(t *testing.T) {
	run := newEntrypointRun(t)
	// The link itself lives on the temporary directory's filesystem; its target stands in for
	// the mount. Without -L the link's own device would be compared and the merge would write.
	run.rootfs = run.root
	link := filepath.Join(run.root, "config-link")
	if err := os.Symlink("/proc/self", link); err != nil {
		t.Fatal(err)
	}
	run.configDir = link
	output, code := run.exec()
	if code != 0 || !run.ran(run.agentRan) {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	if got := run.result(); !strings.HasPrefix(got, "exit=0\nwarn: ") || !strings.Contains(got, "lies on a mount ("+link+")") {
		t.Errorf("result = %q", got)
	}
}

func TestEntrypointMergeFailureStopsTheStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permissions this test relies on")
	}
	tests := []struct {
		name   string
		setup  func(t *testing.T, run *entrypointRun)
		reason string
	}{
		{
			name: "target cannot be replaced",
			setup: func(t *testing.T, run *entrypointRun) {
				if err := os.WriteFile(run.target(), []byte(bakedClaudeJSON), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(run.home, 0o500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(run.home, 0o700) })
			},
			reason: "cannot write to ",
		},
		{
			name: "patch is not JSON",
			setup: func(t *testing.T, run *entrypointRun) {
				run.writePatch("{not json")
				if err := os.WriteFile(run.target(), []byte(bakedClaudeJSON), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			reason: "jq exited with",
		},
		{
			name: "target is not JSON",
			setup: func(t *testing.T, run *entrypointRun) {
				if err := os.WriteFile(run.target(), []byte("{broken"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			reason: "jq exited with",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			run := newEntrypointRun(t)
			test.setup(t, run)
			before, _ := os.ReadFile(run.target())

			output, code := run.exec()
			if code == 0 {
				t.Fatalf("entrypoint succeeded:\n%s", output)
			}
			if run.ran(run.hookRan) || run.ran(run.agentRan) {
				t.Error("the prestart hook or the agent ran after a failed merge")
			}
			want := "exit=1\nerror: MCP servers from the host could not be merged into " + run.target() + ": " + test.reason
			if got := run.result(); !strings.HasPrefix(got, want) {
				t.Errorf("result = %q, want %s…", got, want)
			}
			if !strings.Contains(output, "::hole-agent-start failed claude: MCP servers from the host could not be merged") ||
				!strings.Contains(output, "ERROR: MCP servers from the host could not be merged into "+run.target()) {
				t.Errorf("output lacks the marker or the error:\n%s", output)
			}
			if after, _ := os.ReadFile(run.target()); string(after) != string(before) {
				t.Errorf("a failed merge changed the target:\n%s", after)
			}
			if _, err := os.Stat(run.target() + ".hole-tmp"); err == nil {
				t.Error("the temporary file was left behind")
			}
		})
	}
}

// The gate is the directory: a patch the sandbox user cannot read still enters the block, which
// then reads it through sudo where the host allows that, and fails loudly where it does not.
func TestEntrypointUnreadablePatchStillEntersTheBlock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	run := newEntrypointRun(t)
	if err := os.WriteFile(run.target(), []byte(bakedClaudeJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(run.patchDir, "patch.json"), 0o000); err != nil {
		t.Fatal(err)
	}
	output, code := run.exec()
	if exec.Command("sudo", "-n", "true").Run() == nil {
		if code != 0 || run.result() != "exit=0" {
			t.Errorf("the sudo fallback did not read the patch (exit %d, result %q):\n%s", code, run.result(), output)
		}
		return
	}
	if code == 0 || !strings.Contains(run.result(), ": cannot read ") {
		t.Errorf("exit %d, result %q, want a failed read:\n%s", code, run.result(), output)
	}
}

// The loop itself, independent of claude: every installed script runs with its data directory and
// report file, warnings do not stop the start, and a failing script without an error line still
// ends the container with its exit code in the marker.
func TestEntrypointRunsAgentStartScripts(t *testing.T) {
	run := newEntrypointRun(t)
	writeScript(t, filepath.Join(run.agentStart, "aaa.sh"),
		"#!/bin/bash\necho \"warn: data is $HOLE_AGENT_DATA\" >>\"$HOLE_AGENT_REPORT\"\n")
	output, code := run.exec()
	if code != 0 || !run.ran(run.agentRan) {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	report, _ := os.ReadFile(filepath.Join(run.state, "aaa.report"))
	if want := "warn: data is " + filepath.Join(run.dataRoot, "aaa") + "\n"; string(report) != want {
		t.Errorf("report = %q, want %q", report, want)
	}

	run = newEntrypointRun(t)
	writeScript(t, filepath.Join(run.agentStart, "aaa.sh"), "#!/bin/bash\nexit 4\n")
	output, code = run.exec()
	if code != 4 {
		t.Fatalf("entrypoint exited %d, want the script's 4:\n%s", code, output)
	}
	if run.ran(run.hookRan) || run.ran(run.agentRan) {
		t.Error("the prestart hook or the agent ran after a failed on-start.sh")
	}
	if !strings.Contains(output, "::hole-agent-start failed aaa: exit code 4::") {
		t.Errorf("output lacks the marker:\n%s", output)
	}
	// Scripts run in name order, so the one after the failure never ran.
	if _, err := os.Stat(filepath.Join(run.state, "claude.result")); err == nil {
		t.Error("a script after the failing one ran")
	}
}

// A ~/.claude.json that is a link (into a persisted directory, say) would be replaced by a
// regular file on rename; it is left alone with a warning.
func TestEntrypointSkipsALinkedTarget(t *testing.T) {
	run := newEntrypointRun(t)
	persisted := filepath.Join(run.root, "persisted.json")
	if err := os.WriteFile(persisted, []byte(bakedClaudeJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(persisted, run.target()); err != nil {
		t.Fatal(err)
	}
	if output, code := run.exec(); code != 0 || !run.ran(run.agentRan) {
		t.Fatalf("entrypoint exited %d:\n%s", code, output)
	}
	if got := run.result(); !strings.HasPrefix(got, "exit=0\nwarn: ") || !strings.Contains(got, "is a link or a mount") {
		t.Errorf("result = %q", got)
	}
	if info, err := os.Lstat(run.target()); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
	if data, _ := os.ReadFile(persisted); string(data) != bakedClaudeJSON {
		t.Error("the link target was written")
	}
}

// A failing script that removed its report still leaves the marker, with its own exit code.
func TestEntrypointMarkerWithoutAReport(t *testing.T) {
	run := newEntrypointRun(t)
	writeScript(t, filepath.Join(run.agentStart, "aaa.sh"), "#!/bin/bash\nrm -f \"$HOLE_AGENT_REPORT\"\nexit 7\n")
	output, code := run.exec()
	if code != 7 || !strings.Contains(output, "::hole-agent-start failed aaa: exit code 7::") {
		t.Errorf("exit %d, output:\n%s", code, output)
	}
}

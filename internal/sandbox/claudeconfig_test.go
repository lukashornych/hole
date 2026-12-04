package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/claudeconfig"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/hostenv"
	"github.com/lukashornych/hole/v2/internal/network"
)

const claudeHostFile = `{
  "mcpServers": {
    "context7": {"type": "http", "url": "https://mcp.context7.com/mcp?key=query-secret"},
    "metrics": {"type": "sse", "url": "https://sse.example.com:8443/events"},
    "local": {"type": "http", "url": "http://localhost:3000/mcp"},
    "templated": {"type": "http", "url": "https://${MCP_HOST}/mcp"},
    "fs": {"type": "stdio", "command": "npx", "args": ["-y", "arg-secret"], "env": {"TOKEN": "env-secret"}},
    "container": {"type": "stdio", "command": "docker", "args": ["run", "mcp"]},
    "dynamic": {"type": "stdio", "command": "$HOME/bin/mcp"},
    "ipv6": {"type": "http", "url": "http://[fd00::1]:8080/mcp"},
    "gateway": {"type": "http", "url": "http://host.internal:3001/mcp"}
  }
}`

func enabledAgentsNamed(t *testing.T, names ...string) []*agents.Agent {
	t.Helper()
	registry, err := agents.Load("")
	if err != nil {
		t.Fatal(err)
	}
	var enabled []*agents.Agent
	for _, name := range names {
		agent, ok := registry.Get(name)
		if !ok {
			t.Fatalf("builtin agent %s missing", name)
		}
		enabled = append(enabled, agent)
	}
	return enabled
}

func claudeSettings(user, local config.ServerSelection) *config.Settings {
	return &config.Settings{Agents: map[string]config.AgentSettings{
		"claude": {HostConfig: config.HostConfigSettings{UserMcpServers: user, LocalMcpServers: local}},
	}}
}

func policyAllowing(t *testing.T, allow ...string) network.Policy {
	t.Helper()
	var entries []network.Entry
	for _, raw := range allow {
		entry, err := network.ParseEntry(raw)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
	}
	return network.BuildPolicy(entries, nil, nil, false)
}

// planInput is a claude-enabled run against a host file written to a temporary home.
func planInput(t *testing.T, settings *config.Settings, hostFile string) claudeHostConfigInput {
	t.Helper()
	home := t.TempDir()
	path := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(path, []byte(hostFile), 0o600); err != nil {
		t.Fatal(err)
	}
	return claudeHostConfigInput{
		host:           hostenv.Host{Username: "user", Home: home},
		settings:       settings,
		projectDir:     filepath.Join(home, "project"),
		enabledAgents:  enabledAgentsNamed(t, "claude"),
		policy:         policyAllowing(t),
		hostConfigFile: path,
	}
}

func allServers() config.ServerSelection { return config.ServerSelection{All: true} }

func TestPlanClaudeHostConfigNothingToDo(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(in *claudeHostConfigInput)
	}{
		{"nothing selected", func(in *claudeHostConfigInput) { in.settings = &config.Settings{} }},
		{"claude not enabled", func(in *claudeHostConfigInput) { in.enabledAgents = enabledAgentsNamed(t, "codex") }},
		{"nothing registered", func(in *claudeHostConfigInput) {
			if err := os.WriteFile(in.hostConfigFile, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			in := planInput(t, claudeSettings(allServers(), config.ServerSelection{}), claudeHostFile)
			test.mutate(&in)
			plan := planClaudeHostConfig(in)
			if plan.patch != nil || plan.probe.mounted {
				t.Errorf("planned a patch: %s", plan.patch)
			}
		})
	}
}

// The servers reach every claude process in the sandbox, so they are copied whenever claude is
// installed, whichever agent was started.
func TestPlanClaudeHostConfigWhenClaudeIsEnabledButNotStarted(t *testing.T) {
	in := planInput(t, claudeSettings(config.ServerSelection{Names: []string{"fs"}}, config.ServerSelection{}), claudeHostFile)
	in.enabledAgents = enabledAgentsNamed(t, "codex", "claude")
	plan := planClaudeHostConfig(in)
	if plan.patch == nil || !plan.probe.mounted {
		t.Fatal("no patch although claude is enabled")
	}
	var document map[string]any
	if err := json.Unmarshal(plan.patch, &document); err != nil {
		t.Fatal(err)
	}
	if got := config.SortedKeys(document["mcpServers"].(map[string]any)); !reflect.DeepEqual(got, []string{"fs"}) {
		t.Errorf("patch servers = %v", got)
	}
	if !reflect.DeepEqual(plan.infos, []string{"Copying MCP servers from the host into Claude: user: fs"}) {
		t.Errorf("infos = %q", plan.infos)
	}
}

func TestPlanClaudeHostConfigMessages(t *testing.T) {
	in := planInput(t, claudeSettings(allServers(), config.ServerSelection{}), claudeHostFile)
	zone, err := network.ParseHostGatewayDomain("host.internal:3000")
	if err != nil {
		t.Fatal(err)
	}
	entry, err := network.ParseEntry("mcp.context7.com")
	if err != nil {
		t.Fatal(err)
	}
	in.policy = network.BuildPolicy([]network.Entry{entry}, nil, []network.HostGatewayDomain{zone}, false)
	plan := planClaudeHostConfig(in)

	want := []string{
		"MCP servers copied from the host use hosts that network.allow does not cover, so they will not connect:\n" +
			"  metrics (sse): sse.example.com:8443\n" +
			`Add to network.allow: "sse.example.com:8443"`,
		"MCP server 'gateway' (http) uses host.internal:3001, a host gateway domain without that port; add the port " +
			"to its network.hostGatewayDomains entry.",
		"MCP server 'ipv6' (http) uses an IPv6 address, which network.allow does not support, so it will not connect.",
		"MCP server 'local' (http) points at localhost:3000, which inside the sandbox is the sandbox itself. " +
			"To reach a server on your host, register it as host.internal:3000 and add that to network.hostGatewayDomains.",
		"MCP server 'templated' (http): cannot tell which host its URL uses, check network.allow yourself.",
		"MCP server 'container' (stdio) runs 'docker', which needs 'container.docker' (or --with-docker) in the sandbox.",
	}
	if !reflect.DeepEqual(plan.warnings, want) {
		t.Errorf("warnings =\n%s\nwant\n%s", strings.Join(plan.warnings, "\n"), strings.Join(want, "\n"))
	}
	// npx is probed in the container; docker got its own warning, and a command with a variable
	// is Claude's to expand.
	var probed []string
	for _, server := range plan.probe.stdio {
		probed = append(probed, server.Command)
	}
	if !reflect.DeepEqual(probed, []string{"npx"}) {
		t.Errorf("probed commands = %v, want [npx]", probed)
	}
	for _, message := range append(append([]string{}, plan.warnings...), plan.infos...) {
		for _, secret := range []string{"query-secret", "env-secret", "arg-secret", "/mcp", "/events"} {
			if strings.Contains(message, secret) {
				t.Errorf("message leaks %q: %s", secret, message)
			}
		}
	}
}

func TestPlanClaudeHostConfigDefaultPortEntriesAreBare(t *testing.T) {
	in := planInput(t, claudeSettings(config.ServerSelection{Names: []string{"context7"}}, config.ServerSelection{}), claudeHostFile)
	plan := planClaudeHostConfig(in)
	if len(plan.warnings) != 1 || !strings.HasSuffix(plan.warnings[0], `Add to network.allow: "mcp.context7.com"`) {
		t.Errorf("warnings = %q", plan.warnings)
	}
}

// An undefined variable in CLAUDE_CONFIG_DIR is warned about where `environment` is rendered; the
// host-side check gives up on the value instead of expanding (and warning) again.
func TestSandboxClaudeConfigFileWithAnUndefinedVariable(t *testing.T) {
	host := hostenv.Host{Home: "/home/user"}
	settings := &config.Settings{Environment: map[string]string{"CLAUDE_CONFIG_DIR": "$HOLE_TEST_UNDEFINED_VARIABLE/claude"}}
	if target, ok := sandboxClaudeConfigFile(settings, host); ok {
		t.Errorf("target = %q, want none", target)
	}
	settings.Environment["CLAUDE_CONFIG_DIR"] = "$HOME/.config/claude"
	if target, ok := sandboxClaudeConfigFile(settings, host); !ok || target != "/home/user/.config/claude/.claude.json" {
		t.Errorf("target = %q, %v", target, ok)
	}
}

func TestPlanClaudeHostConfigUnrestrictedPrintsNoEndpointHints(t *testing.T) {
	in := planInput(t, claudeSettings(allServers(), config.ServerSelection{}), claudeHostFile)
	in.policy = network.BuildPolicy(nil, nil, nil, true)
	in.dockerEnabled = true
	plan := planClaudeHostConfig(in)
	if len(plan.warnings) != 0 {
		t.Errorf("warnings under -u: %q", plan.warnings)
	}
}

func TestPlanClaudeHostConfigLocalScopeUsesTheMainRepository(t *testing.T) {
	settings := claudeSettings(config.ServerSelection{}, allServers())
	in := planInput(t, settings, `{}`)
	mainRepo := filepath.Join(in.host.Home, "main")
	hostFile := `{"projects": {"` + mainRepo + `": {"mcpServers": {"db": {"type": "stdio", "command": "db"}}}}}`
	if err := os.WriteFile(in.hostConfigFile, []byte(hostFile), 0o600); err != nil {
		t.Fatal(err)
	}
	in.mainRepository = func() string { return mainRepo }
	plan := planClaudeHostConfig(in)
	var document map[string]any
	if err := json.Unmarshal(plan.patch, &document); err != nil {
		t.Fatalf("patch %s: %v", plan.patch, err)
	}
	if got := config.SortedKeys(document["projects"].(map[string]any)); !reflect.DeepEqual(got, []string{mainRepo, in.projectDir}) {
		t.Errorf("project keys = %v", got)
	}
}

// A Claude config the sandbox already reads from the host has the host's servers; Hole copies
// nothing and never writes to it.
func TestPlanClaudeHostConfigSkipsATargetMountedFromTheHost(t *testing.T) {
	hostDir := t.TempDir()
	hostFile := filepath.Join(hostDir, ".claude.json")
	if err := os.WriteFile(hostFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name        string
		include     map[string]config.Include
		environment map[string]string
		skipped     bool
	}{
		{
			name:    "~/.claude.json itself",
			include: map[string]config.Include{hostFile: {Path: "~/.claude.json"}},
			skipped: true,
		},
		{
			name:        "CLAUDE_CONFIG_DIR equal to an included directory",
			include:     map[string]config.Include{hostDir: {Path: "~/.config/claude"}},
			environment: map[string]string{"CLAUDE_CONFIG_DIR": "$HOME/.config/claude"},
			skipped:     true,
		},
		{
			name:        "CLAUDE_CONFIG_DIR under an included directory",
			include:     map[string]config.Include{hostDir: {Path: "~/.config"}},
			environment: map[string]string{"CLAUDE_CONFIG_DIR": "$HOME/.config/claude"},
			skipped:     true,
		},
		{
			name:        "CLAUDE_CONFIG_DIR no include covers",
			include:     map[string]config.Include{hostDir: {Path: "~/.config/other"}},
			environment: map[string]string{"CLAUDE_CONFIG_DIR": "$HOME/.config/claude"},
		},
		{
			name:    "an include whose host path is missing mounts nothing",
			include: map[string]config.Include{filepath.Join(hostDir, "absent"): {Path: "~/.claude.json"}},
		},
		{
			name:    "a sibling path with the same prefix",
			include: map[string]config.Include{hostDir: {Path: "~/.claude.json.d"}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			settings := claudeSettings(config.ServerSelection{Names: []string{"fs"}}, config.ServerSelection{})
			settings.Files.Include = test.include
			settings.Environment = test.environment
			plan := planClaudeHostConfig(planInput(t, settings, claudeHostFile))
			if test.skipped {
				if plan.patch != nil || len(plan.infos) != 1 || !strings.Contains(plan.infos[0], "comes from the host through files.include") {
					t.Errorf("not skipped: patch %s, infos %q", plan.patch, plan.infos)
				}
				return
			}
			if plan.patch == nil {
				t.Errorf("skipped: infos %q", plan.infos)
			}
		})
	}
}

func TestPrepareClaudeHostConfigWritesAPrivatePatch(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(claudeHostFile), 0o600); err != nil {
		t.Fatal(err)
	}
	runTmpDir := t.TempDir()
	settings := claudeSettings(config.ServerSelection{Names: []string{"fs"}}, config.ServerSelection{})
	dir, probe := prepareClaudeHostConfig(runTmpDir, hostenv.Host{Home: home}, settings,
		Options{ProjectDir: filepath.Join(home, "project")}, policyAllowing(t), false, enabledAgentsNamed(t, "claude"))
	if dir != filepath.Join(runTmpDir, "agent-data", "claude") || !probe.mounted {
		t.Fatalf("dir = %q, probe = %+v", dir, probe)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "patch.json"): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", path, info.Mode().Perm(), want)
		}
	}

	// Nothing selected: no directory, nothing to mount.
	emptyRun := t.TempDir()
	dir, probe = prepareClaudeHostConfig(emptyRun, hostenv.Host{Home: home}, &config.Settings{},
		Options{ProjectDir: home}, policyAllowing(t), false, enabledAgentsNamed(t, "claude"))
	if dir != "" || probe.mounted {
		t.Errorf("nothing selected gave dir %q, probe %+v", dir, probe)
	}
	if _, err := os.Stat(filepath.Join(emptyRun, "agent-data")); err == nil {
		t.Error("a patch directory was created with nothing selected")
	}
}

func TestAgentDataBindIsOnTheAgentOnly(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true
	runTmpDir := t.TempDir()
	in := testInput(t, projectDir, runTmpDir, settings, Options{})
	dataDir := filepath.Join(runTmpDir, "agent-data", "claude")
	in.agentDataDirs = map[string]string{"claude": dataDir}
	path, _, err := generateCompose(in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	bind := dataDir + ":/tmp/hole-agent-data/claude:ro"
	if strings.Count(content, bind) != 1 {
		t.Fatalf("expected the patch bind exactly once:\n%s", content)
	}
	agentStart := strings.Index(content, "    agent:")
	dockerStart := strings.Index(content, "    docker:")
	bindAt := strings.Index(content, bind)
	if agentStart < 0 || dockerStart < 0 {
		t.Fatalf("services not found:\n%s", content)
	}
	inAgent := bindAt > agentStart && (dockerStart < agentStart || bindAt < dockerStart)
	if !inAgent {
		t.Errorf("the patch bind is not on the agent service:\n%s", content)
	}

	in.agentDataDirs = nil
	path, _, err = generateCompose(in)
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); strings.Contains(string(data), agentDataRoot) {
		t.Error("a bind was generated without a patch")
	}
}

func TestMissingCommandWarnings(t *testing.T) {
	servers := []claudeconfig.Server{
		{Name: "fs", Type: claudeconfig.TypeStdio, Command: "npx"},
		{Name: "py", Type: claudeconfig.TypeStdio, Command: "uvx"},
		{Name: "abs", Type: claudeconfig.TypeStdio, Command: "/opt/mcp/bin/server"},
	}
	got := missingCommandWarnings(servers, "uvx\x00/opt/mcp/bin/server\x00")
	want := []string{
		"MCP server 'py' (stdio): command 'uvx' was not found in the sandbox, the server will fail to start. " +
			"Install it with 'dependencies' or 'hooks.setup'.",
		"MCP server 'abs' (stdio): command '/opt/mcp/bin/server' was not found in the sandbox, the server will fail to start. " +
			"Install it with 'dependencies' or 'hooks.setup'.",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("warnings =\n%q\nwant\n%q", got, want)
	}
	if got := missingCommandWarnings(servers, ""); len(got) != 0 {
		t.Errorf("nothing missing produced %q", got)
	}
}

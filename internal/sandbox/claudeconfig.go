package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/claudeconfig"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/engine"
	"github.com/lukashornych/hole/v2/internal/hostenv"
	"github.com/lukashornych/hole/v2/internal/logging"
	"github.com/lukashornych/hole/v2/internal/network"
	"github.com/lukashornych/hole/v2/internal/worktree"
)

// claudeConfigProbe is what the post-start check needs: whether a patch was mounted at all, and
// the stdio commands to look for inside the container.
type claudeConfigProbe struct {
	mounted bool
	stdio   []claudeconfig.Server
}

// claudeHostConfigInput is everything planClaudeHostConfig reads, so the planning stays free of
// the process environment and of git.
type claudeHostConfigInput struct {
	host           hostenv.Host
	settings       *config.Settings
	projectDir     string
	enabledAgents  []*agents.Agent
	policy         network.Policy
	dockerEnabled  bool
	hostConfigFile string
	// mainRepository is asked only when local scope is selected.
	mainRepository func() string
}

// claudeHostConfigPlan is the outcome of planning: the patch to write (nil for none) and what to
// tell the user.
type claudeHostConfigPlan struct {
	patch    []byte
	warnings []string
	infos    []string
	debugs   []string
	probe    claudeConfigProbe
}

// prepareClaudeHostConfig writes the patch of MCP servers selected by agents.claude.hostConfig
// into the run directory and returns the directory to mount, "" when there is nothing to copy.
// Every problem is a warning and a skip: the sandbox works without the servers.
func prepareClaudeHostConfig(runTmpDir string, host hostenv.Host, settings *config.Settings, opts Options,
	policy network.Policy, dockerEnabled bool, enabledAgents []*agents.Agent) (string, claudeConfigProbe) {
	plan := planClaudeHostConfig(claudeHostConfigInput{
		host:           host,
		settings:       settings,
		projectDir:     opts.ProjectDir,
		enabledAgents:  enabledAgents,
		policy:         policy,
		dockerEnabled:  dockerEnabled,
		hostConfigFile: claudeconfig.HostConfigFile(host.Home, os.Getenv("CLAUDE_CONFIG_DIR")),
		mainRepository: func() string {
			mainRepo, _ := worktree.MainRepository(opts.ProjectDir)
			return mainRepo
		},
	})
	for _, message := range plan.debugs {
		logging.Debug("%s", message)
	}
	for _, message := range plan.infos {
		logging.Info("%s", message)
	}
	for _, message := range plan.warnings {
		logging.Warn("%s", message)
	}
	if plan.patch == nil {
		return "", claudeConfigProbe{}
	}

	// The claude agent's runtime data, merged by its on-start.sh. 0700/0600: the patch carries the
	// servers' tokens. It stays until teardown removes the run directory, like the host's own
	// ~/.claude.json holding the same secrets.
	dir := filepath.Join(runTmpDir, "agent-data", "claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logging.Warn("agents.claude.hostConfig: could not create %s, no MCP servers copied: %v", dir, err)
		return "", claudeConfigProbe{}
	}
	if err := os.WriteFile(filepath.Join(dir, "patch.json"), plan.patch, 0o600); err != nil {
		logging.Warn("agents.claude.hostConfig: could not write the MCP server patch, no MCP servers copied: %v", err)
		return "", claudeConfigProbe{}
	}
	return dir, plan.probe
}

// planClaudeHostConfig decides what to copy and what to say about it.
func planClaudeHostConfig(in claudeHostConfigInput) claudeHostConfigPlan {
	var plan claudeHostConfigPlan
	selection := in.settings.ClaudeHostConfig()
	// Applied whenever claude is installed, not only when it is the started agent: a claude run
	// from a shell, a hook or another tool reads the same file.
	if !containsAgent(in.enabledAgents, "claude") ||
		(!selection.UserMcpServers.Enabled() && !selection.LocalMcpServers.Enabled()) {
		return plan
	}

	if target, ok := sandboxClaudeConfigFile(in.settings, in.host); ok {
		if coveredByInclude(target, in.settings.Files.Include, in.host, in.projectDir) {
			plan.infos = append(plan.infos, fmt.Sprintf(
				"agents.claude.hostConfig: %s comes from the host through files.include, its MCP servers are "+
					"already available — nothing copied", target))
			return plan
		}
	}

	mainRepo := ""
	if selection.LocalMcpServers.Enabled() && in.mainRepository != nil {
		mainRepo = in.mainRepository()
	}
	patch, report := claudeconfig.BuildPatch(claudeconfig.Input{
		HostConfigFile: in.hostConfigFile,
		Selection:      selection,
		ProjectDir:     in.projectDir,
		MainRepository: mainRepo,
	})
	plan.warnings = append(plan.warnings, report.Warnings...)
	plan.infos = append(plan.infos, report.Infos...)
	plan.debugs = append(plan.debugs, report.Debugs...)
	if patch.Empty() {
		return plan
	}
	data, err := patch.Marshal()
	if err != nil {
		plan.warnings = append(plan.warnings, fmt.Sprintf("agents.claude.hostConfig: %v, no MCP servers copied", err))
		return plan
	}
	plan.patch = data
	plan.probe.mounted = true

	var scopes []string
	for _, scope := range []string{claudeconfig.ScopeUser, claudeconfig.ScopeLocal} {
		if names := report.Names(scope); len(names) > 0 {
			scopes = append(scopes, scope+": "+strings.Join(names, ", "))
		}
	}
	plan.infos = append(plan.infos, "Copying MCP servers from the host into Claude: "+strings.Join(scopes, "; "))

	plan.warnings = append(plan.warnings, endpointWarnings(report.Servers, in.policy)...)
	for _, server := range report.Servers {
		if server.Type != claudeconfig.TypeStdio || server.Command == "" || strings.Contains(server.Command, "$") {
			// Claude expands variables in the command; Hole cannot know their value.
			continue
		}
		if (server.Command == "docker" || server.Command == "podman") && !in.dockerEnabled {
			plan.warnings = append(plan.warnings, fmt.Sprintf(
				"MCP server '%s' (stdio) runs '%s', which needs 'container.docker' (or --with-docker) in the sandbox.",
				server.Name, server.Command))
			continue
		}
		plan.probe.stdio = append(plan.probe.stdio, server)
	}
	return plan
}

// sandboxClaudeConfigFile is the file the sandbox's Claude reads: `$CLAUDE_CONFIG_DIR/.claude.json`
// when `environment` sets the variable, `~/.claude.json` otherwise. ok is false for a value Hole
// cannot interpret on the host (relative, or still holding a `$`); on-start.sh's own guard
// covers that case.
func sandboxClaudeConfigFile(settings *config.Settings, host hostenv.Host) (string, bool) {
	raw, set := settings.Environment["CLAUDE_CONFIG_DIR"]
	if !set || raw == "" {
		return filepath.Join(host.Home, ".claude.json"), true
	}
	withHome := strings.NewReplacer("${HOME}", host.Home, "$HOME", host.Home).Replace(raw)
	undefined := false
	os.Expand(withHome, func(name string) string {
		if _, ok := os.LookupEnv(name); !ok {
			undefined = true
		}
		return ""
	})
	// An undefined variable is already warned about once, where `environment` is rendered.
	if undefined {
		return "", false
	}
	value := expandContainerValue(raw, host)
	if !filepath.IsAbs(value) || strings.Contains(value, "$") {
		return "", false
	}
	return filepath.Join(filepath.Clean(value), ".claude.json"), true
}

// coveredByInclude reports whether a files.include entry mounts target or one of its ancestor
// directories. Only entries whose host path exists count — addIncludes skips the others, so they
// mount nothing.
func coveredByInclude(target string, includes map[string]config.Include, host hostenv.Host, projectDir string) bool {
	for _, rawHostPath := range config.SortedKeys(includes) {
		if _, err := os.Stat(host.ResolveHostPath(rawHostPath, projectDir)); err != nil {
			continue
		}
		containerPath := host.ResolveContainerPath(includes[rawHostPath].Path, projectDir)
		if target == containerPath || strings.HasPrefix(target, strings.TrimSuffix(containerPath, "/")+"/") {
			return true
		}
	}
	return false
}

// endpointWarnings checks every copied http and sse server against the egress policy. Only the
// host and port are ever printed: a URL's path, query and userinfo may carry a token.
func endpointWarnings(servers []claudeconfig.Server, policy network.Policy) []string {
	if policy.Unrestricted {
		return nil
	}
	var warnings, blocked, entries []string
	seenEntry := map[string]bool{}
	for _, server := range servers {
		if server.Type != claudeconfig.TypeHTTP && server.Type != claudeconfig.TypeSSE {
			continue
		}
		host, port, ok := server.Endpoint()
		switch {
		case !ok:
			warnings = append(warnings, fmt.Sprintf(
				"MCP server '%s' (%s): cannot tell which host its URL uses, check network.allow yourself.",
				server.Name, server.Type))
		case claudeconfig.IsLoopback(host):
			warnings = append(warnings, fmt.Sprintf(
				"MCP server '%s' (%s) points at %s, which inside the sandbox is the sandbox itself. To reach a "+
					"server on your host, register it as host.internal:%d and add that to network.hostGatewayDomains.",
				server.Name, server.Type, hostPort(host, port), port))
		case strings.Contains(host, ":"):
			warnings = append(warnings, fmt.Sprintf(
				"MCP server '%s' (%s) uses an IPv6 address, which network.allow does not support, so it will not connect.",
				server.Name, server.Type))
		case policy.InHostGatewayZone(host) && !policy.AllowsEndpoint(host, port):
			warnings = append(warnings, fmt.Sprintf(
				"MCP server '%s' (%s) uses %s, a host gateway domain without that port; add the port to its "+
					"network.hostGatewayDomains entry.", server.Name, server.Type, hostPort(host, port)))
		case !policy.AllowsEndpoint(host, port):
			blocked = append(blocked, fmt.Sprintf("  %s (%s): %s", server.Name, server.Type, hostPort(host, port)))
			entry := host
			if port != 443 && port != 80 {
				entry = hostPort(host, port)
			}
			if !seenEntry[entry] {
				seenEntry[entry] = true
				entries = append(entries, strconv.Quote(entry))
			}
		}
	}
	if len(blocked) > 0 {
		warnings = append([]string{
			"MCP servers copied from the host use hosts that network.allow does not cover, so they will not connect:\n" +
				strings.Join(blocked, "\n") + "\n" +
				"Add to network.allow: " + strings.Join(entries, ", "),
		}, warnings...)
	}
	return warnings
}

func hostPort(host string, port int) string {
	return host + ":" + strconv.Itoa(port)
}

// checkClaudeHostConfig looks for the copied stdio servers' commands once the agent is up and the
// agents' start scripts — claude's merged the patch — have succeeded. It only warns.
func checkClaudeHostConfig(containerEngine *engine.Engine, container string, probe claudeConfigProbe) {
	if !probe.mounted {
		return
	}
	warnMissingStdioCommands(containerEngine, container, probe.stdio)
}

// missingCommandScript prints, NUL-terminated, every argument `command -v` cannot find. bash, so
// BASH_ENV gives the PATH the agent inherited (nvm's node among it).
const missingCommandScript = `for c; do command -v -- "$c" >/dev/null 2>&1 || printf '%s\0' "$c"; done`

// warnMissingStdioCommands looks for every copied stdio server's command inside the container.
// Only the command is printed, never args or env.
func warnMissingStdioCommands(containerEngine *engine.Engine, container string, servers []claudeconfig.Server) {
	if len(servers) == 0 {
		return
	}
	args := []string{"bash", "-c", missingCommandScript, "bash"}
	for _, server := range servers {
		args = append(args, server.Command)
	}
	output, err := containerEngine.Exec(container, args...)
	if err != nil {
		logging.Debug("could not look for the MCP servers' commands in %s: %v", container, err)
		return
	}
	for _, warning := range missingCommandWarnings(servers, output) {
		logging.Warn("%s", warning)
	}
}

// missingCommandWarnings renders one warning per server whose command the probe did not find.
func missingCommandWarnings(servers []claudeconfig.Server, probeOutput string) []string {
	missing := map[string]bool{}
	for _, command := range strings.Split(strings.TrimSuffix(probeOutput, "\x00"), "\x00") {
		if command != "" {
			missing[command] = true
		}
	}
	var warnings []string
	for _, server := range servers {
		if missing[server.Command] {
			warnings = append(warnings, fmt.Sprintf(
				"MCP server '%s' (stdio): command '%s' was not found in the sandbox, the server will fail to "+
					"start. Install it with 'dependencies' or 'hooks.setup'.", server.Name, server.Command))
		}
	}
	return warnings
}

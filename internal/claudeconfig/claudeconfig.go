// Package claudeconfig selects parts of the host's Claude Code configuration (~/.claude.json) to
// copy into the sandbox: the MCP servers registered with `claude mcp add`, user and local scope.
//
// It only reads the host file and builds a patch holding the selected servers; claude's
// on-start.sh merges that patch into the sandbox's own file before the agent starts. Nothing here
// returns or reports a server's env, headers, args or URL — they carry tokens.
package claudeconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lukashornych/hole/v2/internal/config"
)

// settingKey prefixes every message, so the user can tell which setting a warning is about.
const settingKey = "agents.claude.hostConfig"

// Server types as Claude Code writes them.
const (
	TypeStdio = "stdio"
	TypeHTTP  = "http"
	TypeSSE   = "sse"
)

// Scopes, named as `claude mcp add --scope` names them.
const (
	ScopeUser  = "user"
	ScopeLocal = "local"
)

// HostConfigFile is the file the host's Claude Code keeps its configuration in:
// `$CLAUDE_CONFIG_DIR/.claude.json` when the variable is set, `~/.claude.json` otherwise.
func HostConfigFile(home, claudeConfigDir string) string {
	if claudeConfigDir != "" {
		return filepath.Join(claudeConfigDir, ".claude.json")
	}
	return filepath.Join(home, ".claude.json")
}

// Input is what BuildPatch reads.
type Input struct {
	// HostConfigFile is the host's Claude configuration, see HostConfigFile.
	HostConfigFile string
	Selection      config.HostConfigSettings
	// ProjectDir is the started project, symlink-resolved.
	ProjectDir string
	// MainRepository is the main repository the project belongs to, "" outside git.
	MainRepository string
}

// Server is one copied server, reduced to what the checks need. URL never leaves the process:
// it may carry a token in its query or userinfo.
type Server struct {
	Scope   string
	Name    string
	Type    string
	Command string
	URL     string
}

// Patch holds the selected servers, each kept byte for byte (compacted) as the host wrote it.
type Patch struct {
	User  map[string]json.RawMessage
	Local map[string]json.RawMessage
	// LocalKeys are the `projects` keys the local servers are written under in the sandbox.
	LocalKeys []string
}

// Empty reports whether the patch copies nothing.
func (p Patch) Empty() bool {
	return len(p.User) == 0 && len(p.Local) == 0
}

// Marshal renders the patch file claude's on-start.sh merges:
// `{"mcpServers":{…},"projects":{"<key>":{"mcpServers":{…}}}}`, each part present only when it
// has servers. HTML escaping is off so a URL keeps its `&` instead of `&`.
func (p Patch) Marshal() ([]byte, error) {
	document := map[string]any{}
	if len(p.User) > 0 {
		document["mcpServers"] = p.User
	}
	if len(p.Local) > 0 {
		projects := map[string]any{}
		for _, key := range p.LocalKeys {
			projects[key] = map[string]any{"mcpServers": p.Local}
		}
		document["projects"] = projects
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(document); err != nil {
		return nil, fmt.Errorf("encode the MCP server patch: %w", err)
	}
	return buffer.Bytes(), nil
}

// Report is what BuildPatch has to say. Messages name servers, scopes, keys and the file, never
// a server's definition.
type Report struct {
	Warnings []string
	Infos    []string
	Debugs   []string
	// Servers are the copied servers, user scope first, each scope in name order.
	Servers []Server
}

// BuildPatch reads the host file and selects the servers. Every problem is a warning and a
// skip: the sandbox works without the servers, only less conveniently.
func BuildPatch(in Input) (Patch, Report) {
	var report Report
	patch := Patch{}
	selection := in.Selection
	if !selection.UserMcpServers.Enabled() && !selection.LocalMcpServers.Enabled() {
		return patch, report
	}

	data, err := os.ReadFile(in.HostConfigFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			report.warn("%s: %s not found, no MCP servers copied", settingKey, in.HostConfigFile)
		} else {
			report.warn("%s: %s could not be read, no MCP servers copied: %v", settingKey, in.HostConfigFile, err)
		}
		return patch, report
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		report.warn("%s: %s is not valid JSON, no MCP servers copied", settingKey, in.HostConfigFile)
		return patch, report
	}

	if selection.UserMcpServers.Enabled() {
		servers, ok := serverMap(root["mcpServers"])
		if !ok {
			report.warn("%s: %s has an unexpected mcpServers value, no user-scope MCP servers copied",
				settingKey, in.HostConfigFile)
		} else {
			if len(servers) == 0 {
				report.info("%s: no user-scope MCP servers registered in %s", settingKey, in.HostConfigFile)
			}
			patch.User = selectServers(&report, ScopeUser, "userMcpServers", in.HostConfigFile, servers,
				selection.UserMcpServers)
		}
	}

	if selection.LocalMcpServers.Enabled() {
		hostKey := in.ProjectDir
		if in.MainRepository != "" {
			hostKey = in.MainRepository
		}
		servers, key, ok := localServers(&report, root["projects"], in.HostConfigFile, hostKey, in.ProjectDir)
		if ok {
			if len(servers) == 0 {
				report.info("%s: no local-scope MCP servers registered for %s in %s", settingKey, hostKey, in.HostConfigFile)
			} else {
				report.debug("%s: local-scope MCP servers read from projects[%q]", settingKey, key)
			}
			patch.Local = selectServers(&report, ScopeLocal, "localMcpServers", in.HostConfigFile, servers,
				selection.LocalMcpServers)
			if len(patch.Local) > 0 {
				// Inside the sandbox Claude keys local scope by the main repository only when that
				// repository is mounted there; otherwise git fails and it keys by the working
				// directory. Writing both avoids predicting which applies, and an entry under a
				// key Claude does not use is inert.
				patch.LocalKeys = []string{in.ProjectDir}
				if hostKey != in.ProjectDir {
					patch.LocalKeys = append(patch.LocalKeys, hostKey)
				}
			}
		}
	}
	return patch, report
}

// localServers finds the local-scope servers: under the key the host's Claude uses (the main
// repository inside git, the project directory outside), and, because that keying is
// undocumented and was measured on one Claude Code version, under the project directory when the
// first key has nothing.
func localServers(report *Report, raw json.RawMessage, file, hostKey, projectDir string) (map[string]json.RawMessage, string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, hostKey, true
	}
	var projects map[string]json.RawMessage
	if err := json.Unmarshal(raw, &projects); err != nil {
		report.warn("%s: %s has an unexpected projects value, no local-scope MCP servers copied", settingKey, file)
		return nil, hostKey, false
	}
	keys := []string{hostKey}
	if projectDir != hostKey {
		keys = append(keys, projectDir)
	}
	for _, key := range keys {
		report.debug("%s: looking up local-scope MCP servers under projects[%q]", settingKey, key)
		entry, found := projects[key]
		if !found {
			continue
		}
		var project map[string]json.RawMessage
		if err := json.Unmarshal(entry, &project); err != nil {
			continue
		}
		servers, ok := serverMap(project["mcpServers"])
		if !ok {
			report.warn("%s: %s has an unexpected mcpServers value for %s, no local-scope MCP servers copied",
				settingKey, file, key)
			return nil, key, false
		}
		if len(servers) > 0 {
			return servers, key, true
		}
	}
	return nil, hostKey, true
}

// serverMap decodes an `mcpServers` value shallowly. Absent and null are an empty map; anything
// but an object is not ok.
func serverMap(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return map[string]json.RawMessage{}, true
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, false
	}
	return servers, true
}

// selectServers applies a selection to one scope and records what was copied. Listed names the
// host does not have are reported together, in one warning.
func selectServers(report *Report, scope, feature, file string, servers map[string]json.RawMessage,
	selection config.ServerSelection) map[string]json.RawMessage {
	names := selection.Names
	if selection.All {
		names = config.SortedKeys(servers)
	}
	selected := map[string]json.RawMessage{}
	var missing []string
	for _, name := range names {
		definition, found := servers[name]
		if !found {
			missing = append(missing, name)
			continue
		}
		selected[name] = definition
	}
	if len(missing) > 0 {
		report.warn("%s.%s: not registered in %s, skipped: %s", settingKey, feature, file, strings.Join(missing, ", "))
	}
	for _, name := range config.SortedKeys(selected) {
		report.Servers = append(report.Servers, describe(scope, name, selected[name]))
	}
	if len(selected) == 0 {
		return nil
	}
	return selected
}

// describe reads the fields the checks need. A definition that is not an object yields a server
// with no type, which no check applies to; Claude reports it itself.
func describe(scope, name string, definition json.RawMessage) Server {
	var fields struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		URL     string `json:"url"`
	}
	_ = json.Unmarshal(definition, &fields)
	server := Server{Scope: scope, Name: name, Type: fields.Type, Command: fields.Command, URL: fields.URL}
	if server.Type == "" && server.Command != "" {
		server.Type = TypeStdio
	}
	return server
}

// Names lists the copied servers of one scope.
func (r Report) Names(scope string) []string {
	var names []string
	for _, server := range r.Servers {
		if server.Scope == scope {
			names = append(names, server.Name)
		}
	}
	return names
}

// Endpoint returns the host and port an http or sse server connects to. ok is false when the URL
// cannot be parsed, has no host, names it through a variable Claude expands later (`$`), or uses
// a scheme without a known default port. The host never includes userinfo.
func (s Server) Endpoint() (host string, port int, ok bool) {
	parsed, err := url.Parse(s.URL)
	// A `$` in the host is a variable Claude expands later, whose value Hole cannot know.
	if err != nil || parsed.Hostname() == "" || strings.Contains(parsed.Host, "$") {
		return "", 0, false
	}
	host = strings.ToLower(parsed.Hostname())
	if raw := parsed.Port(); raw != "" {
		port, err = strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return "", 0, false
		}
		return host, port, true
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return host, 443, true
	case "http":
		return host, 80, true
	}
	return "", 0, false
}

// IsLoopback reports whether host names the machine itself — inside the sandbox, the sandbox.
func IsLoopback(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && (addr.IsLoopback() || addr.IsUnspecified())
}

func (r *Report) warn(format string, args ...any) {
	r.Warnings = append(r.Warnings, fmt.Sprintf(format, args...))
}

func (r *Report) info(format string, args ...any) {
	r.Infos = append(r.Infos, fmt.Sprintf(format, args...))
}

func (r *Report) debug(format string, args ...any) {
	r.Debugs = append(r.Debugs, fmt.Sprintf(format, args...))
}

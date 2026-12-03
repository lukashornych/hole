package claudeconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/internal/config"
)

// Secret values in the fixture; no report may ever contain them.
const (
	secretEnv    = "env-secret-0123456789"
	secretHeader = "Bearer header-secret-9876543210"
	secretQuery  = "query-secret-abcdef"
)

const project = "/home/user/projects/app"
const mainRepo = "/home/user/projects/app-main"

// hostFile is a host ~/.claude.json with user-scope and local-scope servers, a large number and
// an unknown field that must survive the copy, and keys Hole must never copy.
const hostFile = `{
  "oauthAccount": {"emailAddress": "someone@example.com"},
  "numStartups": 12,
  "mcpServers": {
    "context7": {"type": "http", "url": "https://mcp.context7.com/mcp?key=` + secretQuery + `&x=1", "headers": {"Authorization": "` + secretHeader + `"}},
    "fs": {"type": "stdio", "command": "npx", "args": ["-y", "server-fs"], "env": {"TOKEN": "` + secretEnv + `"}, "futureField": {"keep": true}, "timeout": 12345678901234567890},
    "legacy": {"command": "uvx", "args": ["legacy"]}
  },
  "projects": {
    "` + mainRepo + `": {
      "allowedTools": [],
      "mcpServers": {
        "jira": {"type": "sse", "url": "https://jira.example.com:8443/sse"}
      }
    },
    "/elsewhere": {"mcpServers": {"other": {"type": "stdio", "command": "other"}}}
  }
}`

func writeHostFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func all() config.ServerSelection { return config.ServerSelection{All: true} }

func names(list ...string) config.ServerSelection { return config.ServerSelection{Names: list} }

// patchDocument renders the patch and parses it back, the way on-start.sh's jq sees it.
func patchDocument(t *testing.T, patch Patch) map[string]any {
	t.Helper()
	data, err := patch.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("patch is not valid JSON: %v\n%s", err, data)
	}
	return document
}

func assertNoSecrets(t *testing.T, report Report) {
	t.Helper()
	var all []string
	all = append(all, report.Warnings...)
	all = append(all, report.Infos...)
	all = append(all, report.Debugs...)
	for _, server := range report.Servers {
		all = append(all, server.Name, server.Command, server.Type)
	}
	for _, message := range all {
		for _, secret := range []string{secretEnv, secretHeader, secretQuery, "server-fs"} {
			if strings.Contains(message, secret) {
				t.Errorf("report leaks %q: %s", secret, message)
			}
		}
	}
}

func TestHostConfigFile(t *testing.T) {
	if got := HostConfigFile("/home/u", ""); got != "/home/u/.claude.json" {
		t.Errorf("default = %s", got)
	}
	if got := HostConfigFile("/home/u", "/home/u/.config/claude"); got != "/home/u/.config/claude/.claude.json" {
		t.Errorf("with CLAUDE_CONFIG_DIR = %s", got)
	}
}

func TestBuildPatchNothingSelected(t *testing.T) {
	patch, report := BuildPatch(Input{HostConfigFile: "/nonexistent/.claude.json", ProjectDir: project})
	if !patch.Empty() || len(report.Warnings) != 0 {
		t.Errorf("nothing selected produced %+v / %+v", patch, report)
	}
}

func TestBuildPatchHostFileProblemsAreWarnings(t *testing.T) {
	tests := []struct {
		name    string
		content *string
		want    string
	}{
		{name: "missing file", content: nil, want: "not found"},
		{name: "invalid JSON", content: ptr("{not json"), want: "is not valid JSON"},
		{name: "mcpServers not an object", content: ptr(`{"mcpServers": []}`), want: "unexpected mcpServers value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".claude.json")
			if test.content != nil {
				path = writeHostFile(t, *test.content)
			}
			patch, report := BuildPatch(Input{
				HostConfigFile: path,
				Selection:      config.HostConfigSettings{UserMcpServers: all()},
				ProjectDir:     project,
			})
			if !patch.Empty() {
				t.Errorf("patch = %+v, want empty", patch)
			}
			if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], test.want) ||
				!strings.Contains(report.Warnings[0], path) {
				t.Errorf("warnings = %q, want one naming %s and %q", report.Warnings, path, test.want)
			}
		})
	}
}

func ptr(value string) *string { return &value }

func TestBuildPatchNoServersRegistered(t *testing.T) {
	path := writeHostFile(t, `{"numStartups": 1}`)
	patch, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{UserMcpServers: all(), LocalMcpServers: all()},
		ProjectDir:     project,
	})
	if !patch.Empty() || len(report.Warnings) != 0 {
		t.Errorf("patch %+v, warnings %q", patch, report.Warnings)
	}
	if len(report.Infos) != 2 || !strings.Contains(report.Infos[1], "for "+project) {
		t.Errorf("infos = %q, want one per scope, the local one naming the key", report.Infos)
	}
}

func TestBuildPatchUserScopeAll(t *testing.T) {
	path := writeHostFile(t, hostFile)
	patch, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{UserMcpServers: all()},
		ProjectDir:     project,
	})
	assertNoSecrets(t, report)
	document := patchDocument(t, patch)
	if _, leaked := document["oauthAccount"]; leaked {
		t.Error("a key other than mcpServers reached the patch")
	}
	if _, present := document["projects"]; present {
		t.Error("local scope reached the patch without being selected")
	}
	servers := document["mcpServers"].(map[string]any)
	if got := config.SortedKeys(servers); !reflect.DeepEqual(got, []string{"context7", "fs", "legacy"}) {
		t.Errorf("servers = %v", got)
	}
	if got := report.Names(ScopeUser); !reflect.DeepEqual(got, []string{"context7", "fs", "legacy"}) {
		t.Errorf("reported servers = %v", got)
	}
}

// The definition is copied, not re-encoded from a model: unknown fields, number formats and
// characters JSON encoders like to escape all survive.
func TestBuildPatchCopiesDefinitionsByteForByte(t *testing.T) {
	path := writeHostFile(t, hostFile)
	patch, _ := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{UserMcpServers: names("fs", "context7")},
		ProjectDir:     project,
	})
	data, err := patch.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"timeout":12345678901234567890`,
		`"futureField":{"keep":true}`,
		`"env":{"TOKEN":"` + secretEnv + `"}`,
		`&x=1`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("patch lost %s:\n%s", want, data)
		}
	}
}

func TestBuildPatchReportsUnknownNamesTogether(t *testing.T) {
	path := writeHostFile(t, hostFile)
	patch, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{UserMcpServers: names("fs", "nope", "gone")},
		ProjectDir:     project,
	})
	if got := config.SortedKeys(patch.User); !reflect.DeepEqual(got, []string{"fs"}) {
		t.Errorf("copied %v, want [fs]", got)
	}
	want := "agents.claude.hostConfig.userMcpServers: not registered in " + path + ", skipped: nope, gone"
	if !reflect.DeepEqual(report.Warnings, []string{want}) {
		t.Errorf("warnings = %q, want %q", report.Warnings, want)
	}
}

func TestBuildPatchLocalScopeUnderTheRepositoryRoot(t *testing.T) {
	path := writeHostFile(t, hostFile)
	patch, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{LocalMcpServers: all()},
		ProjectDir:     project,
		MainRepository: mainRepo,
	})
	if len(report.Warnings) != 0 {
		t.Errorf("warnings = %q", report.Warnings)
	}
	document := patchDocument(t, patch)
	if _, present := document["mcpServers"]; present {
		t.Error("user scope reached the patch without being selected")
	}
	projects := document["projects"].(map[string]any)
	// Written under both keys: the sandbox's Claude uses the repository root only when the
	// repository is mounted there.
	if got := config.SortedKeys(projects); !reflect.DeepEqual(got, []string{project, mainRepo}) {
		t.Fatalf("project keys = %v", got)
	}
	for key, entry := range projects {
		servers := entry.(map[string]any)["mcpServers"].(map[string]any)
		if got := config.SortedKeys(servers); !reflect.DeepEqual(got, []string{"jira"}) {
			t.Errorf("servers under %s = %v", key, got)
		}
		if len(entry.(map[string]any)) != 1 {
			t.Errorf("project entry %s carries more than mcpServers: %v", key, entry)
		}
	}
}

func TestBuildPatchLocalScopeOutsideGit(t *testing.T) {
	path := writeHostFile(t, `{"projects": {"`+project+`": {"mcpServers": {"db": {"type": "stdio", "command": "db-mcp"}}}}}`)
	patch, _ := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{LocalMcpServers: names("db")},
		ProjectDir:     project,
	})
	if !reflect.DeepEqual(patch.LocalKeys, []string{project}) || len(patch.Local) != 1 {
		t.Errorf("patch = %+v, want db under the project directory only", patch)
	}
}

// The keying rule is undocumented, so a host that stored servers under the project directory
// although the project is inside a repository is still read.
func TestBuildPatchLocalScopeFallsBackToTheProjectDirectory(t *testing.T) {
	path := writeHostFile(t, `{"projects": {
		"`+mainRepo+`": {"allowedTools": []},
		"`+project+`": {"mcpServers": {"db": {"type": "stdio", "command": "db-mcp"}}}
	}}`)
	patch, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{LocalMcpServers: all()},
		ProjectDir:     project,
		MainRepository: mainRepo,
	})
	if len(patch.Local) != 1 || !reflect.DeepEqual(patch.LocalKeys, []string{project, mainRepo}) {
		t.Errorf("patch = %+v", patch)
	}
	if len(report.Infos) != 0 {
		t.Errorf("infos = %q, want none — servers were found", report.Infos)
	}
}

func TestBuildPatchLocalScopeNothingForTheProject(t *testing.T) {
	path := writeHostFile(t, hostFile)
	patch, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{LocalMcpServers: all()},
		ProjectDir:     "/home/user/unrelated",
	})
	if !patch.Empty() {
		t.Errorf("patch = %+v, want empty", patch)
	}
	want := "agents.claude.hostConfig: no local-scope MCP servers registered for /home/user/unrelated in " + path
	if !reflect.DeepEqual(report.Infos, []string{want}) {
		t.Errorf("infos = %q, want %q", report.Infos, want)
	}
}

func TestBuildPatchClassifiesServers(t *testing.T) {
	path := writeHostFile(t, hostFile)
	_, report := BuildPatch(Input{
		HostConfigFile: path,
		Selection:      config.HostConfigSettings{UserMcpServers: all(), LocalMcpServers: all()},
		ProjectDir:     project,
		MainRepository: mainRepo,
	})
	got := map[string]string{}
	for _, server := range report.Servers {
		got[server.Scope+"/"+server.Name] = server.Type
	}
	want := map[string]string{
		"user/context7": TypeHTTP,
		"user/fs":       TypeStdio,
		"user/legacy":   TypeStdio, // no type, but a command
		"local/jira":    TypeSSE,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("types = %v, want %v", got, want)
	}
	assertNoSecrets(t, report)
}

func TestServerEndpoint(t *testing.T) {
	tests := []struct {
		url  string
		host string
		port int
		ok   bool
	}{
		{"https://mcp.example.com/mcp", "mcp.example.com", 443, true},
		{"http://mcp.example.com/mcp", "mcp.example.com", 80, true},
		{"https://MCP.example.com:8443/sse?token=x", "mcp.example.com", 8443, true},
		{"https://user:pass@mcp.example.com/mcp", "mcp.example.com", 443, true},
		{"http://localhost:3000/mcp", "localhost", 3000, true},
		{"http://[::1]:3000/mcp", "::1", 3000, true},
		{"https://${MCP_HOST}/mcp", "", 0, false},
		{"https://$MCP_HOST/mcp", "", 0, false},
		{"https://mcp.example.com/${PATH_PART}", "mcp.example.com", 443, true},
		{"not a url", "", 0, false},
		{"ws://mcp.example.com/mcp", "", 0, false},
		{"https://mcp.example.com:99999/", "", 0, false},
		{"", "", 0, false},
	}
	for _, test := range tests {
		t.Run(test.url, func(t *testing.T) {
			host, port, ok := Server{URL: test.url}.Endpoint()
			if host != test.host || port != test.port || ok != test.ok {
				t.Errorf("Endpoint() = %q, %d, %v, want %q, %d, %v", host, port, ok, test.host, test.port, test.ok)
			}
		})
	}
}

func TestIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LOCALHOST": true, "127.0.0.1": true, "::1": true,
		"127.0.0.2": true, "0.0.0.0": true, "::": true,
		"host.internal": false, "10.0.0.1": false, "fd00::1": false, "example.com": false,
	} {
		if got := IsLoopback(host); got != want {
			t.Errorf("IsLoopback(%s) = %v, want %v", host, got, want)
		}
	}
}

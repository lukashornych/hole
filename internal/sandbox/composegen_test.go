package sandbox

import (
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/dindregistry"
	"github.com/lukashornych/hole/v2/internal/hostenv"
	"github.com/lukashornych/hole/v2/internal/network"
	"github.com/lukashornych/hole/v2/internal/worktree"
	"gopkg.in/yaml.v3"
)

var updateGolden = flag.Bool("update", false, "rewrite golden compose files")

// fixture builds a project directory with files worth excluding and a library next to it.
func fixture(t *testing.T) (projectDir, libraryDir string) {
	t.Helper()
	root := t.TempDir()
	projectDir = filepath.Join(root, "demo")
	libraryDir = filepath.Join(root, "shared-lib")

	for _, file := range []string{
		filepath.Join(projectDir, ".env"),
		filepath.Join(projectDir, "secrets", "key.pem"),
		filepath.Join(projectDir, "config", "app.yaml"),
		filepath.Join(libraryDir, "lib.go"),
		filepath.Join(libraryDir, ".env"),
	} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return projectDir, libraryDir
}

func testHost() hostenv.Host {
	return hostenv.Host{Username: "dev", Home: "/home/dev", UID: "1000", GID: "1000"}
}

func testInput(t *testing.T, projectDir, runTmpDir string, settings *config.Settings, opts Options) composeInput {
	t.Helper()
	registry, err := agents.Load("")
	if err != nil {
		t.Fatal(err)
	}
	claude, ok := registry.Get("claude")
	if !ok {
		t.Fatal("builtin claude agent missing")
	}
	enabled, err := registry.ResolveEnabled(settings.Container.EnabledAgents)
	if err != nil {
		t.Fatal(err)
	}
	opts.ProjectDir = projectDir

	sandboxNet, err := parsePrefix("10.222.0.0/24")
	if err != nil {
		t.Fatal(err)
	}
	internetNet, err := parsePrefix("10.222.1.0/24")
	if err != nil {
		t.Fatal(err)
	}

	dindVolume := ""
	if settings.Container.Docker || opts.WithDocker {
		dindVolume = "hole-sandbox-docker-data-hole-sandbox-demo-abcd1234-xyz123"
	}

	return composeInput{
		instanceName:   "hole-sandbox-demo-abcd1234-xyz123",
		projectName:    "demo-abcd1234",
		runTmpDir:      runTmpDir,
		buildContext:   filepath.Join(runTmpDir, "agent"),
		gatewayConfDir: filepath.Join(runTmpDir, "gateway-conf"),
		prestartDir:    filepath.Join(runTmpDir, "prestart-scripts"),
		sandboxNetwork: allocatedNetwork{name: "hole-sandbox-demo-abcd1234-xyz123_sandbox", subnet: sandboxNet},
		internetNet:    allocatedNetwork{name: "hole-sandbox-demo-abcd1234-xyz123_internet", subnet: internetNet},
		gatewayIP:      "10.222.0.53",
		imageRef:       "hole-sandbox/agent-demo-abcd1234:0123456789ab",
		gatewayImage:   "hole-sandbox/gateway:0123456789ab",
		settings:       settings,
		host:           testHost(),
		startupAgent:   claude,
		enabledAgents:  enabled,
		policy:         network.BuildPolicy(nil, nil, nil, false),
		dockerEnabled:  settings.Container.Docker || opts.WithDocker,
		dindVolume:     dindVolume,
		interactive:    true,
		opts:           opts,
	}
}

func TestGenerateComposeGolden(t *testing.T) {
	projectDir, libraryDir := fixture(t)
	// A real file, so the `full` case shows a mounted include rather than a warned-away one —
	// and, being marked `docker`, its mirror onto the sidecar.
	includedFile := filepath.Join(t.TempDir(), "settings.xml")
	if err := os.WriteFile(includedFile, []byte("<settings/>"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		settings *config.Settings
		opts     Options
		// nonInteractive drops the TTY, the way a piped or CI run does.
		nonInteractive bool
		maskVolume     string
		// claudeHostConfig mounts claude's runtime data directory (the MCP server patch).
		claudeHostConfig bool
	}{
		{
			name:     "minimal",
			settings: &config.Settings{},
		},
		{
			name: "full",
			settings: func() *config.Settings {
				settings := &config.Settings{}
				settings.Files.Exclude = []string{".env", "secrets", "config/*.yaml"}
				settings.Files.Include = map[string]config.Include{includedFile: {Path: "~/.m2/settings.xml", Docker: true}}
				settings.Libraries = map[string]config.Library{libraryDir: {Path: "/libs/shared", ReadWrite: false}}
				settings.Dependencies = []string{"make", "gcc"}
				settings.Environment = map[string]string{"MODE": "test", "ANOTHER": "value"}
				settings.Container.MemoryLimit = "8g"
				settings.Container.MemorySwapLimit = "8g"
				settings.Container.BaseImage = "ubuntu:24.04"
				settings.Container.Docker = true
				settings.Container.AptMirrors.AMD64 = []string{"http://cz.archive.ubuntu.com/ubuntu/", "http://archive.ubuntu.com/ubuntu/"}
				settings.Container.AptMirrors.ARM64 = []string{"http://mirror.example.com/ubuntu-ports/"}
				return settings
			}(),
			maskVolume: "hole-sandbox-masks-hole-sandbox-demo-abcd1234-xyz123",
		},
		{
			name:     "debug",
			settings: &config.Settings{},
			opts:     Options{Debug: true},
		},
		{
			name:     "agent args",
			settings: &config.Settings{},
			opts:     Options{AgentArgs: []string{"-p", "explain $HOME"}},
		},
		{
			// With the sidecar, to show `--env` reaches it too; the overridden setting holds an
			// undefined variable, which must not be expanded (or warned about).
			name: "env",
			settings: func() *config.Settings {
				settings := &config.Settings{}
				settings.Container.Docker = true
				settings.Environment = map[string]string{"MODE": "$HOLE_TEST_NOT_SET", "KEPT": "settings"}
				return settings
			}(),
			opts: Options{Environment: []string{"MODE=first", "LITERAL=$HOME/x", "MODE=cli", "EMPTY=", "EQUALS=a=b"}},
		},
		{
			name:           "non interactive",
			settings:       &config.Settings{},
			nonInteractive: true,
		},
		{
			// With the sidecar, to show the patch reaches the agent only.
			name: "claude host config",
			settings: func() *config.Settings {
				settings := &config.Settings{}
				settings.Container.Docker = true
				return settings
			}(),
			claudeHostConfig: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runTmpDir := t.TempDir()
			in := testInput(t, projectDir, runTmpDir, test.settings, test.opts)
			in.interactive = !test.nonInteractive
			in.maskVolume = test.maskVolume
			if test.claudeHostConfig {
				in.agentDataDirs = map[string]string{"claude": filepath.Join(runTmpDir, "agent-data", "claude")}
			}
			path, _, err := generateCompose(in)
			if err != nil {
				t.Fatalf("generateCompose: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// Temp paths differ per run; normalise them so the golden file stays stable.
			normalized := strings.ReplaceAll(string(data), runTmpDir, "<RUN>")
			normalized = strings.ReplaceAll(normalized, projectDir, "<PROJECT>")
			normalized = strings.ReplaceAll(normalized, libraryDir, "<LIBRARY>")
			normalized = strings.ReplaceAll(normalized, includedFile, "<INCLUDE>")

			golden := filepath.Join("testdata", strings.ReplaceAll(test.name, " ", "-")+".yml")
			if *updateGolden {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, []byte(normalized), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("read golden %s: %v (run 'go test ./internal/sandbox -update')", golden, err)
			}
			if normalized != string(want) {
				t.Errorf("generated compose file differs from %s:\n--- got ---\n%s\n--- want ---\n%s", golden, normalized, want)
			}
		})
	}
}

func TestGenerateComposeMirrorsExclusionsOnDinD(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Files.Exclude = []string{".env", "secrets"}
	settings.Container.Docker = true

	runTmpDir := t.TempDir()
	path, _, err := generateCompose(testInput(t, projectDir, runTmpDir, settings, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)

	// `docker build` inside the sandbox must not see what the agent cannot see.
	occurrences := strings.Count(content, "/dev/null:"+projectDir+"/.env:ro")
	if occurrences != 2 {
		t.Errorf("expected the .env exclusion on both the agent and the sidecar, found %d", occurrences)
	}
}

var (
	digestPinned = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	sidecarImage = regexp.MustCompile(`(?m)^\s+image: (docker[:@]\S+)$`)
)

// TestGeneratedComposePinsSidecarImageByDigest pins the generated artifact rather than the
// constant: a floating tag would let the daemon inside every sandbox change under a fixed Hole
// version, so the reference must carry a digest no matter how it is assembled.
func TestGeneratedComposePinsSidecarImageByDigest(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true

	runTmpDir := t.TempDir()
	path, _, err := generateCompose(testInput(t, projectDir, runTmpDir, settings, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sidecar := sidecarImage.FindStringSubmatch(string(data))
	if sidecar == nil {
		t.Fatalf("no Docker-in-Docker sidecar image in the compose file:\n%s", data)
	}
	if !digestPinned.MatchString(sidecar[1]) {
		t.Errorf("sidecar image %q is not pinned by digest", sidecar[1])
	}
}

// TestPinnedImagesCarryNoTag guards the other half of the pin: the digest identifies the image on
// its own, so a tag beside it is redundant information that can drift — it belongs in a comment.
func TestPinnedImagesCarryNoTag(t *testing.T) {
	for _, reference := range []string{dindImage, dindregistry.Image} {
		if !digestPinned.MatchString(reference) {
			t.Errorf("%q is not pinned by digest", reference)
			continue
		}
		if repository, _, _ := strings.Cut(reference, "@"); strings.Contains(repository, ":") {
			t.Errorf("%q carries both a tag and a digest", reference)
		}
	}
}

// Without a mask volume — an engine that cannot mount volume subpaths — a directory is hidden by
// a tmpfs, and by nothing that touches the host: a bind of a host path nested inside another host
// path is what Docker Desktop's Docker VMM drops a second after start.
func TestGenerateComposeExcludesDirectoriesWithTmpfs(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Files.Exclude = []string{"secrets"}

	runTmpDir := t.TempDir()
	path, masks, err := generateCompose(testInput(t, projectDir, runTmpDir, settings, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	excluded := projectDir + "/secrets"
	if !strings.Contains(string(data), "tmpfs:\n            - "+excluded+":exec\n") {
		t.Errorf("excluded directory is not masked by a tmpfs:\n%s", data)
	}
	if strings.Contains(string(data), "excluded-dirs") {
		t.Errorf("excluded directory still binds a host placeholder:\n%s", data)
	}
	if _, err := os.Stat(filepath.Join(runTmpDir, "excluded-dirs")); err == nil {
		t.Error("a placeholder directory was created on the host")
	}
	if !reflect.DeepEqual(masks.targets, []string{excluded}) {
		t.Errorf("mask targets = %v, want the excluded directory checked after start", masks.targets)
	}
	if strings.Contains(string(data), "subpath") {
		t.Errorf("the tmpfs fallback still mounts a volume subpath:\n%s", data)
	}
}

// With a mask volume, every excluded directory is its own subpath of the one volume, on the agent
// and the sidecar alike, and the volume is declared external — Hole owns its lifecycle.
func TestGenerateComposeExcludesDirectoriesWithMaskVolumeSubpaths(t *testing.T) {
	projectDir, _ := fixture(t)
	if err := os.MkdirAll(filepath.Join(projectDir, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{}
	settings.Files.Exclude = []string{"secrets", ".env", "build"}
	settings.Container.Docker = true

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	in.maskVolume = "hole-sandbox-masks-x"
	path, masks, err := generateCompose(in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := string(data)
	for _, entry := range []struct{ target, subpath string }{{"secrets", "0"}, {"build", "1"}} {
		want := "- type: volume\n              source: hole-sandbox-masks-x\n              target: " +
			projectDir + "/" + entry.target + "\n              volume:\n                subpath: \"" + entry.subpath + "\"\n"
		if got := strings.Count(out, want); got != 2 {
			t.Errorf("%s is masked by subpath %s %d times, want once on the agent and once on the sidecar:\n%s",
				entry.target, entry.subpath, got, out)
		}
	}
	if strings.Contains(out, "tmpfs:") {
		t.Errorf("directories are masked by a tmpfs although a mask volume is set:\n%s", out)
	}
	if !strings.Contains(out, "    hole-sandbox-masks-x:\n        external: true\n") {
		t.Errorf("the mask volume is not declared external:\n%s", out)
	}
	if !reflect.DeepEqual(masks.subpaths, []string{"0", "1"}) {
		t.Errorf("subpaths = %v, want one per excluded directory and none for the file", masks.subpaths)
	}
	if !reflect.DeepEqual(masks.targets, []string{projectDir + "/secrets", projectDir + "/.env", projectDir + "/build"}) {
		t.Errorf("mask targets = %v, want every exclusion", masks.targets)
	}
}

// An engine that cannot mount volume subpaths gets tmpfs masks even when a mask volume is
// offered, and the plan carries the reason so Start can warn and skip creating the volume.
func TestGenerateComposeFallsBackToTmpfsWhenSubpathsAreUnsupported(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Files.Exclude = []string{"secrets"}

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	in.maskVolume = "hole-sandbox-masks-x"
	in.subpathUnsupported = func() string { return "compose 2.20.0 is older than 2.26" }
	path, masks, err := generateCompose(in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hole-sandbox-masks-x") {
		t.Errorf("the mask volume is referenced although subpaths are unsupported:\n%s", data)
	}
	if !strings.Contains(string(data), projectDir+"/secrets:exec") {
		t.Errorf("the excluded directory is not masked by a tmpfs:\n%s", data)
	}
	if masks.fallbackReason != "compose 2.20.0 is older than 2.26" {
		t.Errorf("fallback reason = %q, want the engine's", masks.fallbackReason)
	}
}

// A sandbox with no excluded directory needs no mask volume, so the file must not reference one:
// Start only creates the volume when there is a subpath to mount.
func TestGenerateComposeDeclaresNoMaskVolumeWithoutExcludedDirectories(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Files.Exclude = []string{".env"}

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	in.maskVolume = "hole-sandbox-masks-x"
	in.subpathUnsupported = func() string {
		t.Error("the engine was asked about volume subpaths with no directory to mask")
		return ""
	}
	path, masks, err := generateCompose(in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hole-sandbox-masks-x") {
		t.Errorf("the mask volume is referenced with no directory to mask:\n%s", data)
	}
	if len(masks.subpaths) != 0 {
		t.Errorf("subpaths = %v, want none", masks.subpaths)
	}
}

// TestGenerateComposeExcludesSymlinkedDirectoriesAsDirectories covers finding 9 of the security
// audit: classifying with Lstat put a symlinked directory on the file branch, so it got a
// /dev/null over-mount the runtime rejects — a failed start instead of a hidden path.
func TestGenerateComposeExcludesSymlinkedDirectoriesAsDirectories(t *testing.T) {
	projectDir, _ := fixture(t)
	target := filepath.Join(t.TempDir(), "real-secrets")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(projectDir, "linked-secrets")); err != nil {
		t.Skipf("symlinks are not available here: %v", err)
	}
	settings := &config.Settings{}
	settings.Files.Exclude = []string{"linked-secrets"}

	runTmpDir := t.TempDir()
	path, _, err := generateCompose(testInput(t, projectDir, runTmpDir, settings, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "tmpfs:\n            - "+projectDir+"/linked-secrets:exec\n") {
		t.Errorf("a symlinked excluded directory is not masked by a tmpfs:\n%s", data)
	}
	if strings.Contains(string(data), "/dev/null:"+projectDir+"/linked-secrets") {
		t.Error("a symlinked excluded directory was over-mounted with /dev/null")
	}
}

func TestGenerateComposeSkipsMissingPaths(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Files.Exclude = []string{"does-not-exist", "*.absent"}
	settings.Files.Include = map[string]config.Include{"/absolutely/missing": {Path: "/container/missing"}}
	settings.Libraries = map[string]config.Library{"/missing/library": {Path: "/libs/missing"}}

	runTmpDir := t.TempDir()
	logs := captureLogs(t)
	path, masks, err := generateCompose(testInput(t, projectDir, runTmpDir, settings, Options{}))
	if err != nil {
		t.Fatalf("missing paths must be skipped, not fatal: %v", err)
	}
	wantSkipped := []skippedExclusion{
		{entry: "does-not-exist", sourceDir: projectDir},
		{entry: "*.absent", sourceDir: projectDir, glob: true},
	}
	if !reflect.DeepEqual(masks.skipped, wantSkipped) {
		t.Errorf("skipped = %+v, want %+v", masks.skipped, wantSkipped)
	}
	// Generation can run twice per start, so it only collects; Start reports.
	if output := logs.String(); strings.Contains(output, "does-not-exist") || strings.Contains(output, "*.absent") {
		t.Errorf("generateCompose logged a skipped exclusion itself:\n%s", output)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"does-not-exist", "/absolutely/missing", "/missing/library"} {
		if strings.Contains(string(data), unwanted) {
			t.Errorf("missing path %q was mounted anyway", unwanted)
		}
	}
}

func TestAgentCommandExpandsSandboxHome(t *testing.T) {
	projectDir, _ := fixture(t)
	in := testInput(t, projectDir, t.TempDir(), &config.Settings{}, Options{})

	registry, err := agents.Load("")
	if err != nil {
		t.Fatal(err)
	}
	gemini, ok := registry.Get("gemini")
	if !ok {
		t.Fatal("builtin gemini agent missing")
	}
	in.startupAgent = gemini

	command, err := agentCommand(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range command {
		if strings.Contains(part, "$HOME") {
			t.Errorf("command part %q still references $HOME; it must resolve to the sandbox home", part)
		}
	}
	if !strings.HasPrefix(command[0], "/home/dev/") {
		t.Errorf("command part %q was not resolved against the sandbox home", command[0])
	}
}

func TestAgentCommandDebugOverridesAgent(t *testing.T) {
	projectDir, _ := fixture(t)
	in := testInput(t, projectDir, t.TempDir(), &config.Settings{}, Options{Debug: true})
	command, err := agentCommand(in)
	if err != nil {
		t.Fatal(err)
	}
	if len(command) != 1 || command[0] != "bash" {
		t.Errorf("debug mode command = %v, want [bash]", command)
	}
}

func parsePrefix(value string) (netip.Prefix, error) {
	return netip.ParsePrefix(value)
}

func TestAgentCommandAppendsSettingsArgsBeforeCLIArgs(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{
		Agents: map[string]config.AgentSettings{
			"claude": {Args: []string{"--model", "opus"}},
			"gemini": {Args: []string{"--should-be-ignored"}},
		},
	}
	in := testInput(t, projectDir, t.TempDir(), settings, Options{AgentArgs: []string{"--model", "sonnet"}})

	command, err := agentCommand(in)
	if err != nil {
		t.Fatal(err)
	}
	// Settings args come first and the CLI args last, so an ad-hoc flag wins on a repeated
	// value flag; only the started agent's args apply.
	want := []string{"env", "CLAUDE_CODE_SANDBOXED=1", "claude", "--dangerously-skip-permissions", "--model", "opus", "--model", "sonnet"}
	if !reflect.DeepEqual(command, want) {
		t.Errorf("command = %v, want %v", command, want)
	}
}

// Without a profile the merge used to run through plain config.Merge, whose array dedup drops a
// repeated flag — so the agent was launched with `--allowedTools Bash Read`, binding Read as a
// second positional instead of a second flag value.
func TestAgentCommandKeepsRepeatedFlagsWithoutAProfile(t *testing.T) {
	projectDir, _ := fixture(t)
	home := t.TempDir()
	writeSettingsFile(t, filepath.Join(home, ".hole", "settings.json"),
		`{"agents":{"claude":{"args":["--allowedTools","Bash"]}}}`)
	writeSettingsFile(t, filepath.Join(projectDir, ".hole", "settings.json"),
		`{"agents":{"claude":{"args":["--allowedTools","Read"]}}}`)

	host := hostenv.Host{Username: "dev", Home: home}
	documents, err := loadSettingsDocument(host, projectDir, "")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := config.Decode(documents.merged)
	if err != nil {
		t.Fatal(err)
	}

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	command, err := agentCommand(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"env", "CLAUDE_CODE_SANDBOXED=1", "claude", "--dangerously-skip-permissions", "--allowedTools", "Bash", "--allowedTools", "Read"}
	if !reflect.DeepEqual(command, want) {
		t.Errorf("command = %v, want %v", command, want)
	}
}

func writeSettingsFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The sidecar resolves `-v` paths in its own filesystem, so a library has to be mirrored onto it
// or a nested container gets a silently empty directory; the read-only default survives the mirror
// because the daemon is rootless. Exclusions are mirrored so that path cannot be turned into a way
// to read what the agent was meant not to see. A `files.include` entry in the *string* form stays
// off the privileged sidecar — only the object form with `docker: true` is mirrored
// (TestDinDSidecarReceivesFlaggedIncludes). Build contexts need none of it, because the docker
// client streams the context to the daemon.
func TestDinDSidecarReceivesExclusionsAndLibraries(t *testing.T) {
	projectDir, libraryDir := fixture(t)
	// A real file, so the include is actually mounted rather than warned away — otherwise the
	// assertion that it stays off the sidecar would pass for the wrong reason.
	includedFile := filepath.Join(t.TempDir(), "included-secret.txt")
	if err := os.WriteFile(includedFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{}
	settings.Files.Exclude = []string{".env", "secrets"}
	settings.Files.Include = map[string]config.Include{includedFile: {Path: "/opt/included-secret.txt"}}
	settings.Libraries = map[string]config.Library{libraryDir: {Path: "/libs/shared"}}
	settings.Container.Docker = true

	sidecar := dindService(t, testInput(t, projectDir, t.TempDir(), settings, Options{}))

	for _, exposed := range []string{includedFile, "/opt/included-secret.txt"} {
		if strings.Contains(sidecar, exposed) {
			t.Errorf("the privileged sidecar is given the include target %q", exposed)
		}
	}
	if !strings.Contains(sidecar, libraryDir+":/libs/shared") {
		t.Error("the library is not mirrored onto the sidecar; `docker run -v` would see an empty directory")
	}
	// Every exclusion must still reach it, or `docker run -v` inside the sandbox could read a
	// path the agent itself cannot see.
	for _, hidden := range []string{"/dev/null:" + projectDir + "/.env:ro", projectDir + "/secrets"} {
		if !strings.Contains(sidecar, hidden) {
			t.Errorf("exclusion %q is not mirrored onto the sidecar", hidden)
		}
	}
	if !strings.Contains(sidecar, projectDir+":"+projectDir) {
		t.Error("the project mount is missing from the sidecar; bind mounts in user compose files need it")
	}
}

// A library's own files.exclude produces over-mounts inside the library's mount point. Emitted the
// other way round, the library bind would land on top of them and hand the sidecar the excluded
// file. Moby happens to sort mounts by destination depth, but that is the engine's business.
func TestDinDSidecarMountsLibraryBeforeItsExclusions(t *testing.T) {
	projectDir, libraryDir := fixture(t)
	writeSettingsFile(t, filepath.Join(libraryDir, ".hole", "settings.json"), `{"files":{"exclude":[".env"]}}`)
	settings := &config.Settings{}
	settings.Libraries = map[string]config.Library{libraryDir: {Path: "/libs/shared"}}
	settings.Container.Docker = true

	sidecar := dindService(t, testInput(t, projectDir, t.TempDir(), settings, Options{}))

	library := strings.Index(sidecar, libraryDir+":/libs/shared")
	exclusion := strings.Index(sidecar, "/libs/shared/.env")
	if library == -1 || exclusion == -1 {
		t.Fatalf("sidecar is missing the library (%d) or its exclusion (%d):\n%s", library, exclusion, sidecar)
	}
	if library > exclusion {
		t.Error("the library mount is emitted after its own exclusion over-mount, which would unhide it")
	}
}

// HOLE_PROJECT_SETTINGS_FILE replaces only the main project's settings: a library keeps hiding what
// its own .hole/settings.json asks to hide.
func TestLibraryKeepsItsOwnExclusionsUnderAProjectSettingsOverride(t *testing.T) {
	projectDir, libraryDir := fixture(t)
	writeSettingsFile(t, filepath.Join(libraryDir, ".hole", "settings.json"), `{"files":{"exclude":[".env"]}}`)
	override := filepath.Join(t.TempDir(), "wrapper-project.json")
	writeSettingsFile(t, override, `{}`)
	settings := &config.Settings{}
	settings.Libraries = map[string]config.Library{libraryDir: {Path: "/libs/shared"}}

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	in.host.ProjectSettingsOverride = override

	if agent := agentServiceBlock(t, in); !strings.Contains(agent, "/dev/null:/libs/shared/.env:ro") {
		t.Errorf("the library's own exclusion is lost under HOLE_PROJECT_SETTINGS_FILE:\n%s", agent)
	}
}

// A library without a settings file of its own is still covered by the global `files.exclude`,
// end to end: the over-mount must reach the agent and be mirrored onto the sidecar after the
// library bind, or `docker build` in the sandbox reads the file the agent cannot.
func TestGenerateComposeAppliesGlobalExclusionsToALibrary(t *testing.T) {
	projectDir, libraryDir := fixture(t)
	settings := &config.Settings{}
	settings.Libraries = map[string]config.Library{libraryDir: {Path: "/libs/shared"}}
	settings.Container.Docker = true

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	in.globalExclude = []string{".env"}

	agent := agentServiceBlock(t, in)
	if !strings.Contains(agent, "/dev/null:/libs/shared/.env:ro") {
		t.Errorf("the library's .env is not hidden from the agent:\n%s", agent)
	}

	sidecar := dindService(t, in)
	library := strings.Index(sidecar, libraryDir+":/libs/shared")
	exclusion := strings.Index(sidecar, "/dev/null:/libs/shared/.env:ro")
	if library == -1 || exclusion == -1 {
		t.Fatalf("sidecar is missing the library (%d) or its exclusion (%d):\n%s", library, exclusion, sidecar)
	}
	if library > exclusion {
		t.Error("the library mount is emitted after its exclusion over-mount, which would unhide it")
	}
}

// Mirroring must hand the sidecar the same options the agent gets: a default library is `:ro` on
// both, and the read-only-ness of the mirrored one is what the rootless daemon enforces.
func TestDinDSidecarKeepsALibraryReadOnly(t *testing.T) {
	projectDir, libraryDir := fixture(t)
	writableDir := filepath.Join(t.TempDir(), "writable-lib")
	if err := os.MkdirAll(writableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{}
	settings.Libraries = map[string]config.Library{
		libraryDir:  {Path: "/libs/shared"},
		writableDir: {Path: "/libs/writable", ReadWrite: true},
	}
	settings.Container.Docker = true

	sidecar := dindService(t, testInput(t, projectDir, t.TempDir(), settings, Options{}))

	if !strings.Contains(sidecar, libraryDir+":/libs/shared:ro") {
		t.Errorf("the read-only library lost its :ro on the sidecar:\n%s", sidecar)
	}
	if !strings.Contains(sidecar, writableDir+":/libs/writable\n") {
		t.Errorf("the read-write library is not mirrored as read-write:\n%s", sidecar)
	}
}

// An include marked `docker` is mirrored onto the sidecar verbatim, so a container the agent
// starts can bind-mount the very path the agent knows; a plain include is not, which is what
// keeps the sidecar's mount set a subset of the agent's.
func TestDinDSidecarReceivesFlaggedIncludes(t *testing.T) {
	projectDir, _ := fixture(t)
	includeDir := t.TempDir()
	flaggedFile := filepath.Join(includeDir, "settings.xml")
	plainFile := filepath.Join(includeDir, "npmrc")
	for _, file := range []string{flaggedFile, plainFile} {
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings := &config.Settings{}
	settings.Files.Include = map[string]config.Include{
		flaggedFile: {Path: "/opt/settings.xml", Docker: true},
		plainFile:   {Path: "/opt/npmrc"},
	}
	settings.Container.Docker = true

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	sidecar := dindService(t, in)

	if !strings.Contains(sidecar, flaggedFile+":/opt/settings.xml\n") {
		t.Errorf("the flagged include is not mirrored onto the sidecar:\n%s", sidecar)
	}
	for _, unflagged := range []string{plainFile, "/opt/npmrc"} {
		if strings.Contains(sidecar, unflagged) {
			t.Errorf("the privileged sidecar is given the unflagged include target %q", unflagged)
		}
	}
	// Both are the agent's, flag or not: the flag widens the sidecar, never the agent.
	agent := agentServiceBlock(t, in)
	for _, mount := range []string{flaggedFile + ":/opt/settings.xml", plainFile + ":/opt/npmrc"} {
		if !strings.Contains(agent, mount) {
			t.Errorf("the agent is missing the include %q:\n%s", mount, agent)
		}
	}
}

// Same reason libraries precede their exclusions: an over-mount emitted first would be buried
// under a bind that lands on top of it.
func TestDinDSidecarMountsIncludesBeforeExclusions(t *testing.T) {
	projectDir, _ := fixture(t)
	flaggedFile := filepath.Join(t.TempDir(), "settings.xml")
	if err := os.WriteFile(flaggedFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{}
	settings.Files.Exclude = []string{".env"}
	settings.Files.Include = map[string]config.Include{flaggedFile: {Path: "/opt/settings.xml", Docker: true}}
	settings.Container.Docker = true

	sidecar := dindService(t, testInput(t, projectDir, t.TempDir(), settings, Options{}))

	include := strings.Index(sidecar, flaggedFile+":/opt/settings.xml")
	exclusion := strings.Index(sidecar, "/dev/null:"+projectDir+"/.env")
	if include == -1 || exclusion == -1 {
		t.Fatalf("sidecar is missing the include (%d) or the exclusion (%d):\n%s", include, exclusion, sidecar)
	}
	if include > exclusion {
		t.Error("the flagged include is emitted after the exclusion over-mounts")
	}
}

// The flag legitimately lives in a global settings file while --with-docker is toggled per run,
// so it must be a silent no-op when there is no sidecar — exactly like a library.
func TestFlaggedIncludeIsInertWithoutTheSidecar(t *testing.T) {
	projectDir, _ := fixture(t)
	flaggedFile := filepath.Join(t.TempDir(), "settings.xml")
	if err := os.WriteFile(flaggedFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := &config.Settings{}
	settings.Files.Include = map[string]config.Include{flaggedFile: {Path: "/opt/settings.xml", Docker: true}}

	path, _, err := generateCompose(testInput(t, projectDir, t.TempDir(), settings, Options{}))
	if err != nil {
		t.Fatalf("a flagged include without the sidecar must not be an error: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "\n    docker:") {
		t.Error("a flagged include started the sidecar on its own")
	}
	if !strings.Contains(string(data), flaggedFile+":/opt/settings.xml") {
		t.Errorf("the agent lost the include:\n%s", data)
	}
}

// A skipped include must be mirrored nowhere: recording the mount before it is accepted would
// hand the sidecar a bind the agent never got.
func TestDinDSidecarSkipsIncludesThatWereNotMounted(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Files.Exclude = []string{".env"}
	settings.Files.Include = map[string]config.Include{
		// Missing on the host: warned away, so neither service gets it.
		"/absolutely/missing": {Path: "/opt/missing", Docker: true},
		// Target already claimed by the project's own exclusion over-mount: `add` rejects it.
		filepath.Join(projectDir, "config"): {Path: projectDir + "/.env", Docker: true},
	}
	settings.Container.Docker = true

	in := testInput(t, projectDir, t.TempDir(), settings, Options{})
	sidecar := dindService(t, in)

	if strings.Contains(sidecar, "/opt/missing") {
		t.Errorf("a missing flagged include reached the sidecar:\n%s", sidecar)
	}
	if strings.Contains(sidecar, filepath.Join(projectDir, "config")+":") {
		t.Errorf("a rejected duplicate flagged include reached the sidecar:\n%s", sidecar)
	}
}

// agentServiceBlock generates the compose file and returns the agent service block from it.
func agentServiceBlock(t *testing.T, in composeInput) string {
	t.Helper()
	path, _, err := generateCompose(in)
	if err != nil {
		t.Fatalf("generateCompose: %v", err)
	}
	generated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, agent, found := strings.Cut(string(generated), "\n    agent:")
	if !found {
		t.Fatal("no agent service in the generated file")
	}
	if end := strings.Index(agent, "\n    docker:"); end != -1 {
		agent = agent[:end]
	}
	return agent
}

// dindService generates the compose file and returns the docker service block from it.
func dindService(t *testing.T, in composeInput) string {
	t.Helper()
	path, _, err := generateCompose(in)
	if err != nil {
		t.Fatalf("generateCompose: %v", err)
	}
	generated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, sidecar, found := strings.Cut(string(generated), "\n    docker:")
	if !found {
		t.Fatal("no docker service in the generated file")
	}
	// The next service (or the top-level networks key) ends the docker block.
	if end := strings.Index(sidecar, "\n    agent:"); end != -1 {
		sidecar = sidecar[:end]
	}
	return sidecar
}

// 1.x resolved these through Compose's interpolation of the generated file. Escaping `$` to stop
// Compose touching user paths removed that, so Hole expands them itself — against the host, with
// $HOME meaning the sandbox home, exactly as agent command parts already did.
func TestConfiguredValuesExpandHostVariables(t *testing.T) {
	t.Setenv("HOLE_TEST_PROJECT_PATH", "/host/projects/demo")
	projectDir, _ := fixture(t)
	settings := &config.Settings{
		Environment: map[string]string{
			"PROJECT_PATH": "$HOLE_TEST_PROJECT_PATH",
			"BRACED":       "${HOLE_TEST_PROJECT_PATH}/sub",
			"SANDBOX_HOME": "$HOME/.cache",
			"UNDEFINED":    "$HOLE_TEST_NOT_SET",
			"LITERAL":      "no-references-here",
		},
		Agents: map[string]config.AgentSettings{
			"claude": {Args: []string{"--config", "$HOLE_TEST_PROJECT_PATH/agent.json"}},
		},
	}
	in := testInput(t, projectDir, t.TempDir(), settings, Options{AgentArgs: []string{"-p", "cost of $HOLE_TEST_PROJECT_PATH"}})

	environment := containerEnvironment(settings.Environment, nil, in.host)
	want := []string{
		"BRACED=/host/projects/demo/sub",
		"LITERAL=no-references-here",
		"PROJECT_PATH=/host/projects/demo",
		"SANDBOX_HOME=" + in.host.Home + "/.cache",
		// An undefined variable stays literal and only warns, matching the path pipeline.
		"UNDEFINED=$HOLE_TEST_NOT_SET",
	}
	if !reflect.DeepEqual(environment, want) {
		t.Errorf("environment = %v, want %v", environment, want)
	}

	command, err := agentCommand(in)
	if err != nil {
		t.Fatal(err)
	}
	wantCommand := []string{
		"env", "CLAUDE_CODE_SANDBOXED=1", "claude", "--dangerously-skip-permissions",
		"--config", "/host/projects/demo/agent.json",
		// Untouched: the shell already expanded what the user left unquoted, so expanding a
		// command-line argument again would defeat their quoting.
		"-p", "cost of $HOLE_TEST_PROJECT_PATH",
	}
	if !reflect.DeepEqual(command, wantCommand) {
		t.Errorf("command = %v, want %v", command, wantCommand)
	}

	// End to end through the file, because expansion has to happen before `$` escaping: an
	// expanded value must land verbatim, and an unexpanded reference must stay escaped.
	path, _, err := generateCompose(in)
	if err != nil {
		t.Fatalf("generateCompose: %v", err)
	}
	generated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"PROJECT_PATH=/host/projects/demo",
		"UNDEFINED=$$HOLE_TEST_NOT_SET",
		"cost of $$HOLE_TEST_PROJECT_PATH",
	} {
		if !strings.Contains(string(generated), want) {
			t.Errorf("generated compose file is missing %q", want)
		}
	}
}

func TestAgentCommandIgnoresSettingsArgsInDebugMode(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{Agents: map[string]config.AgentSettings{"claude": {Args: []string{"--model", "opus"}}}}
	in := testInput(t, projectDir, t.TempDir(), settings, Options{Debug: true})

	command, err := agentCommand(in)
	if err != nil {
		t.Fatalf("settings args with -d must be ignored, not an error: %v", err)
	}
	if !reflect.DeepEqual(command, []string{"bash"}) {
		t.Errorf("command = %v, want [bash]", command)
	}
}

func TestGenerateComposeRejectsCollidingIncludeTargets(t *testing.T) {
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	// files.include is keyed by host path, so a base mount and a profile mount of different
	// sources can target the same container path. Picking one silently would give the sandbox
	// a different file than the settings describe.
	// One entry in object form: the check is about container paths, not about how an entry
	// happens to be written.
	settings.Files.Include = map[string]config.Include{
		filepath.Join(projectDir, "config"):  {Path: "/work/config"},
		filepath.Join(projectDir, "secrets"): {Path: "/work/config", Docker: true},
	}
	_, _, err := generateCompose(testInput(t, projectDir, t.TempDir(), settings, Options{}))
	if err == nil {
		t.Fatal("two includes targeting the same container path must be fatal")
	}
	if !strings.Contains(err.Error(), "/work/config") {
		t.Errorf("error should name the colliding container path: %v", err)
	}
}

// HOLE_WORKTREES_DIR is the whole mechanism by which the agent learns about the pool, and its
// absence has to stay a reliable signal: a project's own agent instructions guard on it, because
// they are read on the host too and in every sandbox started without a pool.
func TestGenerateComposeExportsThePoolDirectoryOnlyWhenMounted(t *testing.T) {
	projectDir, _ := fixture(t)
	poolDir := projectDir + "-worktrees"
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		t.Fatal(err)
	}

	withPool := testInput(t, projectDir, t.TempDir(), &config.Settings{}, Options{})
	withPool.gitLayout = worktree.Derivation{
		Links: []worktree.Link{{HostPath: poolDir, ReadWrite: true}},
		Pool:  poolDir,
	}
	path, _, err := generateCompose(withPool)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "HOLE_WORKTREES_DIR="+poolDir) {
		t.Errorf("the pool directory is not exported to the agent:\n%s", data)
	}
	// Mounted read-write: the point of the pool is that the agent can create checkouts in it.
	if !strings.Contains(string(data), "- "+poolDir+":"+poolDir+"\n") {
		t.Errorf("the pool is not mounted read-write at its host path:\n%s", data)
	}

	path, _, err = generateCompose(testInput(t, projectDir, t.TempDir(), &config.Settings{}, Options{}))
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "HOLE_WORKTREES_DIR") {
		t.Errorf("the variable is set without a pool:\n%s", data)
	}
}

// The agent CLI is exec'd by the entrypoint, so without an init it is PID 1 and never reaps the
// orphans of its tool calls and hooks — they accumulate as zombies for the sandbox's lifetime.
func TestAgentServiceRunsUnderAnInit(t *testing.T) {
	for _, interactive := range []bool{true, false} {
		projectDir, _ := fixture(t)
		in := testInput(t, projectDir, t.TempDir(), &config.Settings{}, Options{})
		in.interactive = interactive
		path, _, err := generateCompose(in)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			Services map[string]struct {
				Init bool `yaml:"init"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(data, &file); err != nil {
			t.Fatal(err)
		}
		if !file.Services["agent"].Init {
			t.Errorf("interactive=%t: the agent service does not set init: true", interactive)
		}
	}
}

func TestCommandLineEnvironmentOverridesSettingsAndStaysLiteral(t *testing.T) {
	t.Setenv("HOLE_TEST_PROJECT_PATH", "/host/projects/demo")
	projectDir, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true
	settings.Environment = map[string]string{
		"MODE":    "settings",
		"PROJECT": "$HOLE_TEST_PROJECT_PATH",
	}
	in := testInput(t, projectDir, t.TempDir(), settings, Options{
		Environment: []string{"MODE=one", "MODE=two", "RAW=$HOLE_TEST_PROJECT_PATH", "HOMED=$HOME"},
	})

	want := []string{
		// A literal `$` is escaped for Compose, so the container sees it unchanged.
		"- HOMED=$$HOME",
		"- MODE=two",
		"- PROJECT=/host/projects/demo",
		"- RAW=$$HOLE_TEST_PROJECT_PATH",
	}
	for name, block := range map[string]string{"agent": agentServiceBlock(t, in), "docker": dindService(t, in)} {
		for _, entry := range want {
			if !strings.Contains(block, entry) {
				t.Errorf("%s service is missing %q:\n%s", name, entry, block)
			}
		}
		if strings.Contains(block, "MODE=settings") || strings.Contains(block, "MODE=one") {
			t.Errorf("%s service keeps an overridden MODE:\n%s", name, block)
		}
	}
	// The agent keeps Hole's own entries after the user's, sorted output before them.
	agent := agentServiceBlock(t, in)
	if strings.Index(agent, "- RAW=") > strings.Index(agent, "- HOLE_GATEWAY_IP=") {
		t.Errorf("user variables must come before Hole's own:\n%s", agent)
	}
}

func TestParseEnvironment(t *testing.T) {
	valid := map[string]struct {
		raw  []string
		want map[string]string
	}{
		"none":           {raw: nil, want: map[string]string{}},
		"plain":          {raw: []string{"A=1"}, want: map[string]string{"A": "1"}},
		"empty value":    {raw: []string{"A="}, want: map[string]string{"A": ""}},
		"equals inside":  {raw: []string{"A=b=c"}, want: map[string]string{"A": "b=c"}},
		"last wins":      {raw: []string{"A=1", "B=2", "A=3"}, want: map[string]string{"A": "3", "B": "2"}},
		"underscore key": {raw: []string{"_a1=x"}, want: map[string]string{"_a1": "x"}},
	}
	for name, test := range valid {
		t.Run(name, func(t *testing.T) {
			got, err := ParseEnvironment(test.raw)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("got %v, want %v", got, test.want)
			}
		})
	}

	invalid := map[string]struct {
		raw     string
		wantErr string
	}{
		"no equals":          {raw: "A", wantErr: "--env needs KEY=VALUE"},
		"empty":              {raw: "", wantErr: "--env needs KEY=VALUE"},
		"empty name":         {raw: "=x", wantErr: "invalid --env name ''"},
		"leading digit":      {raw: "1X=a", wantErr: "invalid --env name '1X'"},
		"dash":               {raw: "A-B=a", wantErr: "invalid --env name 'A-B'"},
		"gateway":            {raw: "HOLE_GATEWAY_IP=x", wantErr: "--env cannot set HOLE_GATEWAY_IP"},
		"network":            {raw: "HOLE_SANDBOX_NETWORK=x", wantErr: "HOLE_SANDBOX_NETWORK"},
		"worktrees":          {raw: "HOLE_WORKTREES_DIR=x", wantErr: "HOLE_WORKTREES_DIR"},
		"docker host":        {raw: "DOCKER_HOST=x", wantErr: "DOCKER_HOST"},
		"tls certdir":        {raw: "DOCKER_TLS_CERTDIR=x", wantErr: "DOCKER_TLS_CERTDIR"},
		"rootless":           {raw: "HOLE_DOCKER_ROOTLESS=x", wantErr: "HOLE_DOCKER_ROOTLESS"},
		"rootless container": {raw: "HOLE_DOCKER_CONTAINER=x", wantErr: "HOLE_DOCKER_CONTAINER"},
	}
	for name, test := range invalid {
		t.Run(name, func(t *testing.T) {
			_, err := ParseEnvironment([]string{"OK=1", test.raw})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("err = %v, want one containing %q", err, test.wantErr)
			}
		})
	}
}

// A secret passed as a value must not end up in an error message.
func TestParseEnvironmentKeepsValuesOutOfErrors(t *testing.T) {
	for _, raw := range []string{"1X=secret-value", "DOCKER_HOST=secret-value", "secret-value"} {
		_, err := ParseEnvironment([]string{raw})
		if err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Errorf("%s: err = %v", raw, err)
		}
	}
}

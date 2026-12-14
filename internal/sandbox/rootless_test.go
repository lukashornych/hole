package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/internal/compose"
	"github.com/lukashornych/hole/v2/internal/config"
	"gopkg.in/yaml.v3"
)

func rootlessCompose(t *testing.T, in composeInput) (*compose.File, []byte) {
	t.Helper()
	path, _, err := generateCompose(in)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// ServiceVolume uses custom marshaling; inspect services using a generic map below.
	var file compose.File
	// Skip volumes when decoding the typed service model.
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, svc := range raw["services"].(map[string]any) {
		delete(svc.(map[string]any), "volumes")
	}
	stripped, _ := yaml.Marshal(raw)
	if err := yaml.Unmarshal(stripped, &file); err != nil {
		t.Fatal(err)
	}
	return &file, data
}

func TestRootlessComposeIsolationAndRouting(t *testing.T) {
	project, lib := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true
	settings.Container.DockerRootless = true
	settings.Environment = map[string]string{"PATH": "/hostile", "DOCKERD": "/hostile/dockerd", "DOCKER_HOST": "tcp://other:2375"}
	settings.Libraries = map[string]config.Library{lib: {Path: "/libs/shared", ReadWrite: true}}
	in := testInput(t, project, t.TempDir(), settings, Options{Environment: []string{"DOCKERD=/hostile/cli"}})
	in.host.UID = "123456"
	in.host.GID = "234567"
	f, data := rootlessCompose(t, in)
	sidecar := f.Services["docker"]
	if sidecar.Privileged || sidecar.User != "123456:234567" {
		t.Fatalf("privilege/identity: %+v", sidecar)
	}
	if !reflect.DeepEqual(sidecar.CapAdd, []string{"SETUID", "SETGID"}) || !reflect.DeepEqual(sidecar.CapDrop, []string{"ALL"}) {
		t.Fatalf("unexpected capabilities: %+v", sidecar)
	}
	if !reflect.DeepEqual(sidecar.Devices, []string{"/dev/net/tun:/dev/net/tun:rw"}) {
		t.Fatalf("TUN must be the only passed device: %v", sidecar.Devices)
	}
	if sidecar.Build.Args["SUBID_START"] != "234568" {
		t.Fatal("subordinate IDs overlap mapped user")
	}
	for _, v := range sidecar.Environment {
		if strings.Contains(v, "hostile") || strings.Contains(v, "other") {
			t.Fatalf("inherited daemon environment: %s", v)
		}
	}
	if len(sidecar.Networks) != 1 || sidecar.Networks["sandbox"] == nil {
		t.Fatal("sidecar bypasses gateway")
	}
	route := f.Services["docker-route"]
	if route.Privileged || route.NetworkMode != "service:docker" || !reflect.DeepEqual(route.CapAdd, []string{"NET_ADMIN"}) {
		t.Fatalf("route helper: %+v", route)
	}
	if len(route.Devices) != 0 {
		t.Fatal("route helper must not receive TUN")
	}
	if route.DependsOn["docker"].Condition != "service_started" {
		t.Fatal("circular health dependency")
	}
	agent := f.Services["agent"]
	if agent.DependsOn["docker-route"].Condition != "service_completed_successfully" || agent.DependsOn["docker"].Condition != "service_healthy" {
		t.Fatal("hooks can run before routing/daemon ready")
	}
	if !strings.Contains(string(data), lib+":/libs/shared") {
		t.Fatal("RW library mirror missing")
	}
	raw, err := os.ReadFile(filepath.Join(in.runTmpDir, "rootless-daemon.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg["rootless"] != true || cfg["data-root"] != dindDataRoot || cfg["exec-root"] != "/run/user/123456/exec" {
		t.Fatalf("config: %s", raw)
	}
	if !reflect.DeepEqual(cfg["dns"], []any{in.gatewayIP}) {
		t.Fatalf("DNS can bypass policy: %s", raw)
	}
	if _, exists := cfg["bridge"]; exists {
		t.Fatal("plain docker run must retain its default network")
	}
}

func TestRootlessOffByteIdentical(t *testing.T) {
	project, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true
	in := testInput(t, project, t.TempDir(), settings, Options{})
	_, before := rootlessCompose(t, in)
	settings.Container.DockerRootless = true
	rootlessCompose(t, in)
	settings.Container.DockerRootless = false
	_, after := rootlessCompose(t, in)
	if string(before) != string(after) {
		t.Fatal("rootless opt-out changed compose output")
	}
	// Existing TestGenerateComposeGolden pins this result against pre-feature files.
}

// Memory limits exist for the agent container; they must not turn into a sidecar prerequisite
// that no unprivileged sidecar can meet.
func TestRootlessMemoryLimitsStayOnAgent(t *testing.T) {
	project, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true
	settings.Container.DockerRootless = true
	settings.Container.MemoryLimit = "20g"
	settings.Container.MemorySwapLimit = "26g"
	f, _ := rootlessCompose(t, testInput(t, project, t.TempDir(), settings, Options{}))
	if agent := f.Services["agent"]; agent.MemLimit != "20g" || agent.MemswapLimit != "26g" {
		t.Fatalf("agent limits: %q %q", agent.MemLimit, agent.MemswapLimit)
	}
	sidecar := f.Services["docker"]
	if sidecar.MemLimit != "" || sidecar.MemswapLimit != "" {
		t.Fatalf("sidecar received agent limits: %q %q", sidecar.MemLimit, sidecar.MemswapLimit)
	}
	for _, v := range sidecar.Environment {
		if strings.HasPrefix(v, "HOLE_REQUIRE_CGROUP") {
			t.Fatalf("agent memory limits gate the sidecar: %s", v)
		}
	}
}

// The global-preference case: dockerRootless from settings, the sidecar only from --with-docker.
func TestRootlessAppliesWithDockerFlag(t *testing.T) {
	project, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.DockerRootless = true
	in := testInput(t, project, t.TempDir(), settings, Options{WithDocker: true})
	if err := validateRootlessSettings(settings, in.dockerEnabled, in.host); err != nil {
		t.Fatal(err)
	}
	f, _ := rootlessCompose(t, in)
	sidecar := f.Services["docker"]
	if sidecar == nil || sidecar.Privileged || !reflect.DeepEqual(sidecar.CapDrop, []string{"ALL"}) {
		t.Fatalf("--with-docker did not start the unprivileged sidecar: %+v", sidecar)
	}
	if f.Services["docker-route"] == nil {
		t.Fatal("--with-docker did not add the route helper")
	}
}

// dockerRootless is a mode preference: without container.docker or --with-docker it changes nothing.
func TestRootlessWithoutSidecarIsNoOp(t *testing.T) {
	project, _ := fixture(t)
	settings := &config.Settings{}
	in := testInput(t, project, t.TempDir(), settings, Options{})
	_, before := rootlessCompose(t, in)
	settings.Container.DockerRootless = true
	_, after := rootlessCompose(t, in)
	if string(before) != string(after) {
		t.Fatal("rootless preference changed compose output without a sidecar")
	}
	if env := rootlessHookEnv(settings, false, "inst"); len(env) != 0 {
		t.Fatalf("hooks told about a sidecar that does not exist: %v", env)
	}
	want := []string{"HOLE_DOCKER_ROOTLESS=1", "HOLE_DOCKER_CONTAINER=inst-docker-1"}
	if env := rootlessHookEnv(settings, true, "inst"); !reflect.DeepEqual(env, want) {
		t.Fatalf("rootless hook env = %v, want %v", env, want)
	}
	settings.Container.DockerRootless = false
	if env := rootlessHookEnv(settings, true, "inst"); len(env) != 0 {
		t.Fatalf("privileged sidecar got rootless hook env: %v", env)
	}
}

func TestRootlessSettingsPrerequisites(t *testing.T) {
	settings := &config.Settings{}
	settings.Container.DockerRootless = true
	host := testHost()
	// A mode preference without a sidecar is a no-op, even for a host that could not run it.
	host.UID = "0"
	if err := validateRootlessSettings(settings, false, host); err != nil {
		t.Fatal("rootless without a sidecar must be ignored:", err)
	}
	if err := validateRootlessSettings(settings, true, host); err == nil || !strings.Contains(err.Error(), "non-root") {
		t.Fatal(err)
	}
	host.UID = "invalid"
	if err := validateRootlessSettings(settings, true, host); err == nil {
		t.Fatal("invalid UID accepted")
	}
	settings.Container.DockerRootless = false
	if err := validateRootlessSettings(settings, false, host); err != nil {
		t.Fatal("legacy path changed", err)
	}
}

func TestRootlessMaterializesAllImageSources(t *testing.T) {
	project, _ := fixture(t)
	settings := &config.Settings{}
	settings.Container.Docker = true
	settings.Container.DockerRootless = true
	in := testInput(t, project, t.TempDir(), settings, Options{})
	file, _ := rootlessCompose(t, in)
	for _, name := range []string{"Dockerfile", "launch.sh", "daemon.sh", "health.sh", "hole-dockerd-netns"} {
		if _, err := os.Stat(filepath.Join(file.Services["docker"].Build.Context, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// A failed prerequisite must reach the final error, not only the warnings above it.
func TestRootlessFailureReason(t *testing.T) {
	for _, test := range []struct{ name, logs, want string }{
		{"userns prerequisite", "configuration OK\nhole rootless: unprivileged user namespaces are not enabled (check user.max_user_namespaces)\n",
			"unprivileged user namespaces are not enabled (check user.max_user_namespaces)"},
		{"last reason wins", "hole rootless: first\nnoise\nhole rootless: second\r\n", "second"},
		{"no launcher reason", "dockerd: something else\n", ""},
		{"empty log", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := rootlessFailureReason(test.logs); got != test.want {
				t.Fatalf("rootlessFailureReason() = %q, want %q", got, test.want)
			}
		})
	}
}

package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/compose"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/hostenv"
	"github.com/lukashornych/hole/v2/internal/logging"
	"github.com/lukashornych/hole/v2/internal/network"
	"github.com/lukashornych/hole/v2/internal/worktree"
)

// dindImage is the Docker-in-Docker sidecar, pinned by digest: a floating tag would let the
// daemon inside every sandbox change under a fixed Hole version. This digest is the
// `docker:dind-rootless` multi-arch index (linux/amd64 + linux/arm64, Docker Engine 29.10.1) as
// published on 2026-11-25. The reference deliberately carries no tag — the digest alone
// identifies the image, and a tag beside it is redundant information that can silently drift out
// of sync — so the tag lives in this comment instead. Refreshing it is a deliberate step, see
// documentation/developer/build-and-release.md.
const dindImage = "docker@sha256:5e9c9ba41ba85de700f2b27e8fca05e85c05c68a5412ac7fd790b07fe039262f"

// dindDataRoot is the rootless daemon's data directory. Unlike a root daemon's
// /var/lib/docker, the rootless entrypoint stores everything under the unprivileged user's
// home, so the instance volume and the stale-lock cleanup below both target this path.
const dindDataRoot = "/home/rootless/.local/share/docker"

// dindEntrypoint wraps the rootless dind entrypoint. It runs as root only long enough to point
// the sidecar's default route at the gateway (route changes need NET_ADMIN, which the
// unprivileged user lacks) and to clear the state a hard-killed daemon leaves in the instance
// volume, then drops to the unprivileged `rootless` user before exec'ing dockerd. Running the
// daemon rootless is what stops a container the agent starts through it from reaching the host,
// even though the sidecar is still privileged (which dind requires). HOME and XDG_RUNTIME_DIR
// must be set explicitly because `su` keeps root's environment, and the rootless daemon needs
// its own. `$@` forwards any dockerd flags (the registry mirror) through to the entrypoint.
const dindEntrypoint = `ip route replace default via ${HOLE_GATEWAY_IP} || echo "WARNING: could not set gateway route" >&2
rm -rf /home/rootless/.local/share/docker/containerd/daemon/io.containerd.metadata.v1.bolt/meta.db-lock
rm -f /run/user/1000/docker.pid
exec su rootless -c "HOME=/home/rootless XDG_RUNTIME_DIR=/run/user/1000 exec dockerd-entrypoint.sh $@"
`

type composeInput struct {
	instanceName   string
	projectName    string
	runTmpDir      string
	buildContext   string
	gatewayConfDir string
	prestartDir    string
	hasPrestart    bool
	sandboxNetwork allocatedNetwork
	internetNet    allocatedNetwork
	gatewayIP      string
	imageRef       string
	gatewayImage   string
	settings       *config.Settings
	// globalExclude is the global `files.exclude` (global file plus the global overlays of the
	// selected profile chain), applied to every checkout that is not the project. The project
	// mount is covered by `settings`, which already merges the global patterns in.
	globalExclude []string
	host          hostenv.Host
	startupAgent  *agents.Agent
	enabledAgents []*agents.Agent
	policy        network.Policy
	dockerEnabled bool
	dindVolume    string
	// maskVolume is the sandbox's mask volume, whose subdirectories hide excluded directories.
	// Empty means the engine cannot mount volume subpaths, and directories are masked with a
	// tmpfs instead.
	maskVolume string
	// subpathUnsupported returns why the engine cannot mount volume subpaths, or "" when it can.
	// It is asked only when maskVolume is set and there is a directory to mask, so a sandbox
	// without one never pays for the engine query. Nil means supported.
	subpathUnsupported func() string
	registryMirror     string
	// gitLayout is what the project's git worktree layout implies: the libraries to mount and,
	// in pool mode, the pool directory (already created on the host by then).
	gitLayout worktree.Derivation
	// interactive is whether the CLI has a terminal to hand to the agent. Without one the agent
	// service gets no TTY and no open stdin, so its process reads EOF and exits instead of
	// waiting forever for input nobody can send.
	interactive bool
	opts        Options

	// agentDataDirs are the agents' runtime data directories for their on-start.sh, by agent name.
	agentDataDirs map[string]string
}

// maskPlan is what the generated compose file expects of the sandbox's masks: the container paths
// every exclusion hides, which verifyMasks asserts once the sandbox is up, and the subdirectories
// of the mask volume the directory masks mount, which must exist before any service starts. The
// subpaths are listed whether or not the file uses the volume, so a caller can tell whether there
// are directory masks at all. fallbackReason is set when a mask volume was offered but the engine
// cannot mount its subpaths, so the directories are masked with a tmpfs instead. skipped are the
// exclusions that matched nothing, for the start to report once.
type maskPlan struct {
	targets        []string
	subpaths       []string
	fallbackReason string
	skipped        []skippedExclusion
}

// generateCompose writes the single compose file for this run and returns its path together
// with its maskPlan.
func generateCompose(in composeInput) (string, maskPlan, error) {
	// The project mount is added separately: both the agent and the DinD sidecar need it
	// first, while everything the builder collects is shared between them verbatim.
	projectMount := in.projectDir() + ":" + in.projectDir()
	mounts := newMountBuilder(in.host)
	mounts.globalExclude = in.globalExclude
	mounts.seen[in.projectDir()] = true
	if err := mounts.addExclusions(in.projectDir(), in.projectDir(), in.settings.Files.Exclude); err != nil {
		return "", maskPlan{}, err
	}
	if err := mounts.addIncludes(in.settings.Files.Include, in.projectDir()); err != nil {
		return "", maskPlan{}, err
	}
	libraries, err := mergeLibraries(in.host, in.projectDir(), in.settings.Libraries, in.gitLayout.Links, in.opts.Libraries)
	if err != nil {
		return "", maskPlan{}, err
	}
	if err := mounts.addLibraries(libraries, in.projectDir()); err != nil {
		return "", maskPlan{}, err
	}
	// After the libraries, so the pool mount is recorded before the over-mounts inside it.
	if err := mounts.addPoolWorktreeExclusions(in.gitLayout.PoolWorktrees); err != nil {
		return "", maskPlan{}, err
	}
	for _, link := range in.gitLayout.Links {
		logging.Debug("git worktree library: %s (read-write=%v)", link.HostPath, link.ReadWrite)
	}

	agentVolumes := compose.Binds(append([]string{projectMount}, mounts.mounts...)...)
	if in.hasPrestart {
		agentVolumes = append(agentVolumes, compose.Binds(in.prestartDir+":/tmp/prestart-scripts:ro")...)
	}
	// The agent only, never the sidecar: the data may carry secrets. Directories, so nothing
	// depends on how a runtime binds a single file.
	agentVolumes = append(agentVolumes, compose.Binds(agentDataBinds(in.agentDataDirs)...)...)
	// The directory masks go last, after every mount that can contain one. Exactly one of the
	// two forms is non-empty.
	var volumeMasks []compose.ServiceVolume
	var tmpfsMasks []string
	maskVolume := in.maskVolume
	fallbackReason := ""
	if maskVolume != "" && mounts.directoryMasks > 0 && in.subpathUnsupported != nil {
		if fallbackReason = in.subpathUnsupported(); fallbackReason != "" {
			maskVolume = ""
		}
	}
	if maskVolume != "" {
		volumeMasks = mounts.volumeMasks(maskVolume)
	} else {
		tmpfsMasks = mounts.tmpfsMasks()
	}
	agentVolumes = append(agentVolumes, volumeMasks...)

	command, err := agentCommand(in)
	if err != nil {
		return "", maskPlan{}, err
	}

	labels := resourceLabels(in.instanceName, in.projectName)

	commandLineEnv, err := ParseEnvironment(in.opts.Environment)
	if err != nil {
		return "", maskPlan{}, err
	}
	agentEnv := containerEnvironment(in.settings.Environment, commandLineEnv, in.host)
	agentEnv = append(agentEnv,
		"HOLE_GATEWAY_IP="+in.gatewayIP,
		"HOLE_SANDBOX_NETWORK="+in.sandboxNetwork.name,
	)
	if in.dockerEnabled {
		agentEnv = append(agentEnv, "DOCKER_HOST=tcp://docker:2375")
	}
	// Set only when the pool is really mounted, so its absence is a reliable signal for the
	// convention a project's own agent instructions describe.
	if in.gitLayout.Pool != "" {
		agentEnv = append(agentEnv, "HOLE_WORKTREES_DIR="+in.gitLayout.Pool)
	}

	buildArgs := map[string]string{
		"UID":            in.host.BuildUID(),
		"GID":            in.host.BuildGID(),
		"AGENT_USERNAME": in.host.Username,
		"AGENT_HOME":     in.host.Home,
		"CACHEBUST":      cachebustValue(in.opts.Rebuild),
	}
	if packages := strings.Join(in.settings.Dependencies, " "); packages != "" {
		buildArgs["EXTRA_PACKAGES"] = packages
	}
	if in.settings.Container.BaseImage != "" {
		buildArgs["BASE_IMAGE"] = in.settings.Container.BaseImage
	}
	if mirrors := strings.Join(in.settings.Container.AptMirrors.AMD64, " "); mirrors != "" {
		buildArgs["APT_MIRRORS_AMD64"] = mirrors
	}
	if mirrors := strings.Join(in.settings.Container.AptMirrors.ARM64, " "); mirrors != "" {
		buildArgs["APT_MIRRORS_ARM64"] = mirrors
	}

	file := &compose.File{
		Services: map[string]*compose.Service{},
		Networks: map[string]*compose.Network{
			"sandbox":  {External: true, Name: in.sandboxNetwork.name},
			"internet": {External: true, Name: in.internetNet.name},
		},
	}

	file.Services["gateway"] = &compose.Service{
		Image: in.gatewayImage,
		Build: &compose.Build{
			Context:    filepath.Join(in.runTmpDir, "gateway"),
			Dockerfile: "Dockerfile",
		},
		PullPolicy: "never",
		// NET_ADMIN plus IP forwarding is what makes this container a router and firewall.
		CapAdd:  []string{"NET_ADMIN"},
		Sysctls: map[string]string{"net.ipv4.ip_forward": "1"},
		Environment: []string{
			"HOLE_SANDBOX_SUBNET=" + in.sandboxNetwork.subnet.String(),
		},
		Volumes: compose.Binds(
			filepath.Join(in.gatewayConfDir, "Corefile")+":/etc/hole/Corefile:ro",
			filepath.Join(in.gatewayConfDir, "dnsmasq.conf")+":/etc/hole/dnsmasq.conf:ro",
			filepath.Join(in.gatewayConfDir, "nftables.rules")+":/etc/hole/nftables.rules:ro",
		),
		ExtraHosts: []string{"host.internal:host-gateway"},
		Networks: map[string]*compose.ServiceNetwork{
			"sandbox":  {IPv4Address: in.gatewayIP},
			"internet": {},
		},
		// on-failure rather than unless-stopped: a crashed gateway should come back, but a
		// daemon restart must not resurrect a sandbox whose CLI is long gone.
		Restart: "on-failure",
		// dig with an explicit type asks exactly one question, unlike `nslookup <name>`, which
		// also asks AAAA and fails if that query is not answered. dig exits 0 on SERVFAIL, so
		// the probe matches the answer itself — and matches the whole line, because dig prints
		// `;; communications error to 127.0.0.1#53` on stdout when nothing is listening.
		Healthcheck: &compose.Healthcheck{
			Test: []string{"CMD-SHELL", fmt.Sprintf(
				"dig +short +time=1 +tries=1 @127.0.0.1 %s A | grep -qx 127.0.0.1", network.HealthZone)},
			Interval: "2s",
			Timeout:  "2s",
			Retries:  10,
		},
		Labels: labels,
	}

	agentService := &compose.Service{
		Image: in.imageRef,
		Build: &compose.Build{
			Context:    in.buildContext,
			Dockerfile: "Dockerfile",
			Args:       buildArgs,
		},
		PullPolicy: "never",
		// The entrypoint execs the agent CLI, which would otherwise be PID 1 and never reap the
		// orphans of its tool calls and hooks: they pile up as zombies for the sandbox's lifetime.
		Init:        true,
		StdinOpen:   in.interactive,
		TTY:         in.interactive,
		WorkingDir:  in.projectDir(),
		Command:     command,
		Environment: agentEnv,
		Volumes:     agentVolumes,
		Tmpfs:       tmpfsMasks,
		DNS:         []string{in.gatewayIP, "127.0.0.11"},
		CapAdd:      []string{"NET_ADMIN"},
		Networks: map[string]*compose.ServiceNetwork{
			"sandbox": {},
		},
		DependsOn: map[string]compose.Dependency{
			"gateway": compose.ServiceHealthy,
		},
		Labels: labels,
	}
	if limit := in.settings.Container.MemoryLimit; limit != "" {
		agentService.MemLimit = limit
	}
	if limit := in.settings.Container.MemorySwapLimit; limit != "" {
		agentService.MemswapLimit = limit
	}
	if in.dockerEnabled {
		agentService.DependsOn["docker"] = compose.ServiceHealthy
	}
	file.Services["agent"] = agentService

	if in.dockerEnabled {
		dindEnv := []string{"DOCKER_TLS_CERTDIR=", "HOLE_GATEWAY_IP=" + in.gatewayIP}
		dindEnv = append(dindEnv, containerEnvironment(in.settings.Environment, commandLineEnv, in.host)...)

		dindVolumes := []string{projectMount, in.dindVolume + ":" + dindDataRoot}
		// Libraries are mirrored so a container the agent starts through the sidecar can
		// bind-mount one — the daemon resolves `-v` paths in its own filesystem, and an
		// unmirrored path is silently an empty directory there. A `:ro` library stays read-only
		// because the daemon is rootless (see mountBuilder). The exclusion over-mounts are
		// mirrored so that path cannot be used to read what the agent was meant not to see.
		// `files.include` targets are mirrored only when the entry is marked `docker: true`; a
		// plain entry stays off the privileged sidecar. What is mirrored is therefore always a
		// subset of what the agent gets, which is the only honest arrangement: the agent holds
		// DOCKER_HOST, so it can read anything the daemon can bind-mount anyway. Build contexts
		// need none of this — the docker client streams the context, so `docker build` and
		// `buildx` work against paths the daemon cannot see; only a run-time bind mount needs a
		// daemon-side path.
		//
		// Exclusions must come last: a library with its own .hole/settings.json contributes
		// over-mounts *inside* its mount point, and the parent bind has to be emitted first or
		// it would land on top of them and unhide the excluded paths. The tmpfs fallback carries
		// no such ordering — it lives in its own compose key, and the runtime sorts mounts by
		// destination, so a mask always lands on top of the bind that contains it.
		dindVolumes = append(dindVolumes, mounts.libraries...)
		dindVolumes = append(dindVolumes, mounts.dockerIncludes...)
		dindVolumes = append(dindVolumes, mounts.exclusionMounts()...)

		dindCommand := []string{}
		if in.registryMirror != "" {
			// Sandbox-internal traffic is not filtered — the gateway only polices egress to the
			// internet — so the daemon can reach the mirror even with default-deny in force.
			dindCommand = append(dindCommand, "--registry-mirror="+in.registryMirror)
		}

		file.Services["docker"] = &compose.Service{
			Image: dindImage,
			// The entrypoint injects the gateway route as root, then drops to the rootless user.
			User:        "root",
			Privileged:  true,
			Entrypoint:  []string{"sh", "-c", dindEntrypoint, "--"},
			Command:     dindCommand,
			Environment: dindEnv,
			Volumes:     append(compose.Binds(dindVolumes...), volumeMasks...),
			Tmpfs:       tmpfsMasks,
			DNS:         []string{in.gatewayIP, "127.0.0.11"},
			Networks: map[string]*compose.ServiceNetwork{
				"sandbox": {},
			},
			DependsOn: map[string]compose.Dependency{
				"gateway": compose.ServiceHealthy,
			},
			// The rootless daemon has no /var/run/docker.sock, so the probe must reach it over
			// the TCP endpoint the agent uses rather than the default socket path.
			Healthcheck: &compose.Healthcheck{
				Test:     []string{"CMD", "docker", "-H", "tcp://127.0.0.1:2375", "info"},
				Interval: "3s",
				Timeout:  "5s",
				Retries:  10,
			},
			Labels: labels,
		}
		if in.settings.Container.DockerRootless {
			if err := configureRootless(in, file); err != nil {
				return "", maskPlan{}, err
			}
		}
		file.Volumes = map[string]*compose.Volume{
			in.dindVolume: {External: true},
		}
	}
	if len(volumeMasks) > 0 {
		if file.Volumes == nil {
			file.Volumes = map[string]*compose.Volume{}
		}
		file.Volumes[maskVolume] = &compose.Volume{External: true}
	}

	data, err := compose.Marshal(file)
	if err != nil {
		return "", maskPlan{}, err
	}
	path := filepath.Join(in.runTmpDir, "docker-compose.yml")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", maskPlan{}, fmt.Errorf("write compose file: %w", err)
	}
	return path, maskPlan{
		targets:        mounts.maskTargets(),
		subpaths:       mounts.maskSubpaths(),
		fallbackReason: fallbackReason,
		skipped:        mounts.skipped,
	}, nil
}

func (in composeInput) projectDir() string { return in.opts.ProjectDir }

// agentCommand builds the container command: the agent's own command, then the arguments
// configured for it in settings, then the arguments given after `--`.
//
// The CLI arguments come last so an ad-hoc flag overrides a value flag from settings —
// last one wins. Debug mode replaces the whole command with a shell, and settings arguments
// are simply unused there.
func agentCommand(in composeInput) ([]string, error) {
	if in.opts.Debug {
		return []string{"bash"}, nil
	}
	base, err := in.startupAgent.Command()
	if err != nil {
		return nil, err
	}
	// Only the started agent's arguments apply; entries for other agents are ignored.
	settingsArgs := in.settings.AgentArgs(in.startupAgent.Name)

	command := make([]string, 0, len(base)+len(settingsArgs)+len(in.opts.AgentArgs))
	for _, part := range base {
		command = append(command, expandContainerValue(part, in.host))
	}
	// Configured arguments expand for the same reason `environment` does. Arguments from the
	// command line do not: the user's shell already had its chance at them, so expanding again
	// would either double-substitute or defeat the quoting they used to keep a literal `$`.
	for _, part := range settingsArgs {
		command = append(command, expandContainerValue(part, in.host))
	}
	return append(command, in.opts.AgentArgs...), nil
}

// expandContainerValue resolves references in agent command parts. $HOME must become the
// sandbox home (agents pin nvm-installed node binaries by absolute path); other variables
// come from the host environment.
func expandContainerValue(value string, host hostenv.Host) string {
	replaced := strings.NewReplacer(
		"${HOME}", host.Home,
		"$HOME", host.Home,
	).Replace(value)
	return hostenv.ExpandEnvVars(replaced)
}

// containerEnvironment renders the `environment` setting together with the `--env` values, sorted
// by name. Setting values resolve `$VAR` references against the host — 1.x got this from
// Compose's own interpolation of the generated file, which the `$` escaping deliberately removed,
// so the expansion has to happen here instead. `--env` values replace a setting of the same name
// and stay literal, like agent arguments from the command line; a replaced setting is not expanded,
// so it cannot warn about an undefined variable.
func containerEnvironment(environment, commandLine map[string]string, host hostenv.Host) []string {
	merged := make(map[string]string, len(environment)+len(commandLine))
	for key, value := range environment {
		if _, overridden := commandLine[key]; !overridden {
			merged[key] = expandContainerValue(value, host)
		}
	}
	for key, value := range commandLine {
		merged[key] = value
	}
	out := make([]string, 0, len(merged))
	for _, key := range config.SortedKeys(merged) {
		out = append(out, key+"="+merged[key])
	}
	return out
}

// environmentName is what `--env` accepts as a variable name.
var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedEnvironment are the variables Hole sets in the agent container or the DinD sidecar
// itself. They are rejected whether or not this start sets them, so the rule does not depend on
// the start.
var reservedEnvironment = map[string]bool{
	"HOLE_GATEWAY_IP":       true,
	"HOLE_SANDBOX_NETWORK":  true,
	"HOLE_WORKTREES_DIR":    true,
	"HOLE_DOCKER_ROOTLESS":  true,
	"HOLE_DOCKER_CONTAINER": true,
	"DOCKER_HOST":           true,
	"DOCKER_TLS_CERTDIR":    true,
}

// ParseEnvironmentArg splits one `--env KEY=VALUE` value at its first `=`. The value may be empty
// and is never part of an error, since it may be a secret.
func ParseEnvironmentArg(raw string) (key, value string, err error) {
	key, value, found := strings.Cut(raw, "=")
	if !found {
		return "", "", fmt.Errorf("--env needs KEY=VALUE, a value has no '='")
	}
	if !environmentName.MatchString(key) {
		return "", "", fmt.Errorf("invalid --env name '%s': use letters, digits and '_', not starting with a digit", key)
	}
	if reservedEnvironment[key] {
		return "", "", fmt.Errorf("--env cannot set %s: Hole sets it itself", key)
	}
	return key, value, nil
}

// ParseEnvironment turns the `--env` values into variables; of several values for one name the
// last wins.
func ParseEnvironment(raw []string) (map[string]string, error) {
	out := make(map[string]string, len(raw))
	for _, arg := range raw {
		key, value, err := ParseEnvironmentArg(arg)
		if err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, nil
}

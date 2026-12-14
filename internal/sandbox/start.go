package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lukashornych/hole/v2/assets"
	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/dindregistry"
	"github.com/lukashornych/hole/v2/internal/engine"
	"github.com/lukashornych/hole/v2/internal/hooks"
	"github.com/lukashornych/hole/v2/internal/hostenv"
	"github.com/lukashornych/hole/v2/internal/image"
	"github.com/lukashornych/hole/v2/internal/logging"
	"github.com/lukashornych/hole/v2/internal/network"
	"github.com/lukashornych/hole/v2/internal/state"
	"github.com/lukashornych/hole/v2/internal/trust"
	"github.com/lukashornych/hole/v2/internal/update"
	"github.com/lukashornych/hole/v2/internal/version"
	"github.com/lukashornych/hole/v2/internal/worktree"
)

// allocationAttempts bounds subnet allocation retries. Attempt 0 is first-fit; the rest are
// randomised so concurrent starts do not stampede the same candidate.
const allocationAttempts = 10

// Options are the resolved CLI inputs for `hole start`.
type Options struct {
	Agent             string
	Profile           string
	ProjectDir        string
	Debug             bool
	Rebuild           bool
	Unrestricted      bool
	DumpNetworkAccess bool
	WithDocker        bool
	// TrustProject accepts the project settings' host-affecting keys without asking, for
	// runs with no terminal to prompt on.
	TrustProject bool
	// UpdateAgents updates every enabled agent that has an update script inside the existing
	// image before the start, without a full rebuild.
	UpdateAgents bool
	// Libraries are raw --library values: PATH[:MOUNT][:rw].
	Libraries []string
	// Environment are raw --env values: KEY=VALUE, in the order given.
	Environment []string
	AgentArgs   []string
	// LogFile is the run log the watchdog appends to and the CLI relays from.
	LogFile string
	// InstanceID is a caller-chosen instance ID, already format-validated; empty means generate
	// one.
	InstanceID string
	// ShowIgnoredExcludePaths warns about every `files.exclude` entry that matched nothing,
	// instead of only their count.
	ShowIgnoredExcludePaths bool
}

// errInterrupted ends a start that a signal interrupted before the agent container was up.
var errInterrupted = errors.New("interrupted, sandbox not started")

// errInterruptedBeforeAttach ends a start that a signal interrupted after the agent container
// came up but before the terminal was attached.
var errInterruptedBeforeAttach = errors.New("interrupted before attaching to the agent, destroying sandbox")

// Start creates the sandbox, attaches the terminal to the agent and tears everything down
// when the agent exits. It returns the exit code the CLI should use.
func Start(opts Options) (exitCode int, err error) {
	// Before anything exists: a rejected value must leave no instance behind.
	if _, err := ParseEnvironment(opts.Environment); err != nil {
		return 1, err
	}
	// A signal overrides whatever the interrupted step reported, so the CLI always exits
	// with the conventional code for it. The deferred override runs after the deferred
	// teardown below (defers unwind last-registered-first).
	signalled := &atomic.Int32{}
	defer func() {
		if code := signalled.Load(); code != 0 {
			exitCode = int(code)
		}
	}()
	// Registered first, so a signal from here on is buffered for watchSignals instead of killing
	// the process with nothing cleaned up.
	signals := notifySignals()
	interrupted := func() bool { return signalled.Load() != 0 }

	host := hostenv.DetectHost()
	if err := host.ValidateSettingsFile(); err != nil {
		return 1, err
	}
	projectName := hostenv.ProjectName(opts.ProjectDir)
	instanceID := opts.InstanceID
	if instanceID == "" {
		var err error
		if instanceID, err = hostenv.InstanceID(); err != nil {
			return 1, err
		}
	}

	instanceName := hostenv.InstanceName(projectName, instanceID)

	containerEngine, err := engine.Detect()
	if err != nil {
		return 1, err
	}

	store, err := state.NewStore(host.InstancesDir())
	if err != nil {
		return 1, err
	}
	if opts.InstanceID != "" {
		if err := claimInstanceID(store, instanceID, instanceName); err != nil {
			return 1, err
		}
	}

	// Held for the whole run: it is how the watchdog and GC tell a live CLI from one that has
	// exited but not yet been reaped. Taken before the first registry write, because a state file
	// without a held lock and without a watchdog is abandoned to a concurrent GC. For a
	// caller-chosen ID the lock is also the real guard against a twin start in the same project:
	// claimInstanceID cannot see one that holds the lock but has not written its state yet, and
	// taking it before the run temp directory keeps that rejection free of leftovers.
	releaseLiveness, err := store.HoldLiveness(instanceName)
	if err != nil {
		if opts.InstanceID != "" && errors.Is(err, syscall.EWOULDBLOCK) {
			return 1, fmt.Errorf("instance ID '%s' is already in use by %s", instanceID, opts.ProjectDir)
		}
		return 1, err
	}
	defer releaseLiveness()
	// Markers a previous run with the same instance name left behind would tear down or mislabel
	// this one.
	store.ClearMarkers(instanceName)

	runTmpDir, err := host.CreateRunTmpDir()
	if err != nil {
		return 1, err
	}

	instance := &state.Instance{
		InstanceName: instanceName,
		InstanceID:   instanceID,
		ProjectPath:  opts.ProjectDir,
		ProjectName:  projectName,
		Agent:        opts.Agent,
		Profile:      opts.Profile,
		Flags: state.Flags{
			Debug:             opts.Debug,
			Rebuild:           opts.Rebuild,
			Unrestricted:      opts.Unrestricted,
			DumpNetworkAccess: opts.DumpNetworkAccess,
			WithDocker:        opts.WithDocker,
		},
		CLIPID:    os.Getpid(),
		RunTmpDir: runTmpDir,
		LogFile:   opts.LogFile,
		StartedAt: time.Now(),
		Version:   version.Version,
		Phase:     state.PhaseStarting,
	}

	// Registered before any Docker resource exists, so even a startup that aborts in the
	// next few lines leaves a recoverable instance behind rather than an orphan.
	if err := store.Write(instance); err != nil {
		return 1, err
	}

	supervisor := startWatchdog(store, instance)
	defer finishTeardown(containerEngine, host, store, instance, supervisor)
	watchSignals(signals, containerEngine, store, instanceName, signalled)
	if interrupted() {
		return 1, errInterrupted
	}

	documents, err := loadSettingsDocument(host, opts.ProjectDir, opts.Profile)
	if err != nil {
		return 1, err
	}
	settings, err := config.Decode(documents.merged)
	if err != nil {
		return 1, err
	}
	globalSettings, err := config.Decode(documents.globalOnly)
	if err != nil {
		return 1, err
	}

	// Before the settings snapshot below and before any host-side hook: the project file is
	// repository content, and teardown replays cleanupHost from that snapshot, so a start that
	// declines the project's grants must not have recorded one.
	if err := trust.Gate(trust.Options{
		ProjectDir:   opts.ProjectDir,
		SettingsFile: host.ProjectSettingsFile(opts.ProjectDir),
		Document:     documents.project,
		Store:        trust.NewStore(host.HoleDir()),
		Interactive:  engine.IsTerminal(os.Stdin),
		PreApproved:  opts.TrustProject,
		In:           os.Stdin,
		Out:          os.Stderr,
	}); err != nil {
		return 1, err
	}
	if interrupted() {
		return 1, errInterrupted
	}

	gitLayout := worktree.Derive(opts.ProjectDir, worktreeMode(settings), settings.Git.WorktreePool)
	if err := checkSettingsFileNotExposed(host, opts.ProjectDir, settings, gitLayout, opts.Libraries); err != nil {
		return 1, err
	}

	registry, startupAgent, enabledAgents, err := resolveAgents(host, settings, opts.Agent)
	if err != nil {
		return 1, err
	}

	// The snapshot is what runs cleanupHost hooks during teardown — including in the
	// watchdog, which must not depend on settings files that may have changed since.
	if snapshot, err := json.Marshal(documents.merged); err == nil {
		instance.Settings = snapshot
		instance.SettingsFiles = documents.files
		if host.ProjectSettingsFile(opts.ProjectDir) != projectSettingsFile(opts.ProjectDir) {
			instance.ProjectSettingsFile = host.ProjectSettingsOverride
		}
		if err := store.Write(instance); err != nil {
			logging.Warn("could not update the instance registry: %v", err)
		}
	}
	dockerEnabled := settings.Container.Docker || opts.WithDocker
	hookEnv := append(hookEnvironment(host, instance), rootlessHookEnv(settings, dockerEnabled, instanceName)...)
	hookLogDir := hooks.RunLogDir(opts.LogFile)

	policy, base, err := buildPolicy(settings, enabledAgents, opts.Unrestricted)
	if err != nil {
		return 1, err
	}
	// Recorded before the gateway exists, so `hole modify` re-renders from what this run started
	// with, never from settings files or allow.txt that may change while it runs.
	instance.BaseAllow = base.allow
	instance.BaseHostGatewayDomains = base.hostGateway
	if err := store.Write(instance); err != nil {
		logging.Warn("could not update the instance registry: %v", err)
	}

	setupScripts := hooks.Resolve(settings.Hooks.Setup, host, opts.ProjectDir, "setup")
	imageIdentity, err := resolveImage(projectName, settings, globalSettings, registry, enabledAgents,
		host, opts.ProjectDir, setupScripts)
	if err != nil {
		return 1, err
	}

	if err := validateRootlessSettings(settings, dockerEnabled, host); err != nil {
		return 1, err
	}
	instance.ImageRef = imageIdentity.Reference()
	gatewayImage := image.GatewayImage(assets.BuildInputsHash())
	instance.GatewayImage = gatewayImage

	// A sibling workspace of the same project holds a bit-identical image under its own path-keyed
	// repository, and re-tagging it turns the build into a no-op. Before the agent version check,
	// so an adopted image counts as existing.
	if !opts.Rebuild {
		adoptExistingImage(containerEngine, imageIdentity)
	}

	if opts.Debug {
		logging.Warn("Debug mode: opening bash shell instead of agent CLI")
		logging.Line()
	}
	logging.Info("Launching sandbox for: %s", opts.ProjectDir)
	logging.Info("Project name: %s", projectName)
	logging.Info("Instance ID: %s", instanceID)
	if opts.Profile != "" {
		logging.Info("Profile: %s", opts.Profile)
	}
	var agentImage engine.ImageInfo
	agentImageFound := false
	if !opts.Rebuild {
		var err error
		agentImage, agentImageFound, err = containerEngine.ImageInspect(imageIdentity.Reference())
		if err != nil {
			logging.Warn("could not read the agent image: %v", err)
			agentImageFound = false
		}
	}
	logging.Info("Agent image: %s", describeAgentImage(imageIdentity, agentImage, agentImageFound))
	logging.Line()

	updater := &agentUpdater{
		engine:       containerEngine,
		host:         host,
		reference:    imageIdentity.Reference(),
		runTmpDir:    runTmpDir,
		instanceID:   instanceID,
		instanceName: instanceName,
		enabled:      enabledAgents,
		interactive:  engine.IsTerminal(os.Stdin),
		in:           os.Stdin,
		out:          os.Stderr,
		statePath:    host.AgentVersionsFile(),
		interrupted:  interrupted,
		image:        agentImage,
		imageFound:   agentImageFound,
	}
	cleanRebuild := updater.prepare(opts.Rebuild, opts.UpdateAgents, agentUpdateCheckEnabled(settings))
	// An interrupted update build only warns — it must not fail the start — so the signal is the
	// one thing that says the user wanted out.
	if interrupted() {
		return 1, fmt.Errorf("interrupted during the agent update")
	}
	if cleanRebuild {
		// The growth guard's answer: the same path as -r.
		opts.Rebuild = true
		instance.Flags.Rebuild = true
		if err := store.Write(instance); err != nil {
			logging.Warn("could not update the instance registry: %v", err)
		}
	}

	if opts.Rebuild {
		removeForRebuild(containerEngine, imageIdentity.Reference(), gatewayImage)
	}

	if err := hooks.RunSetupHost(hooks.Resolve(settings.Hooks.SetupHost, host, opts.ProjectDir, "setupHost"), hookEnv, hookLogDir); err != nil {
		return 1, err
	}
	if interrupted() {
		return 1, errInterrupted
	}

	// Runs once per version: clears out resources an older Hole (including the bash 1.x line)
	// left behind before this run creates any of its own.
	update.OnVersionChange(host, containerEngine)

	// Backstop for the one case the watchdog cannot cover — CLI and watchdog killed at once
	// — and the place stale networks, volumes and run directories get reclaimed.
	GC(containerEngine, host, store)

	pool, err := network.ParsePool(settings.Network.SubnetPool)
	if err != nil {
		return 1, err
	}
	logging.Info("Creating sandbox networks...")
	sandboxNet, internetNet, err := createNetworks(containerEngine, pool, instanceName, projectName)
	if err != nil {
		return 1, err
	}
	instance.Networks = []string{sandboxNet.name, internetNet.name}
	instance.Subnets = []string{sandboxNet.subnet.String(), internetNet.subnet.String()}
	if err := store.Write(instance); err != nil {
		logging.Warn("could not update the instance registry: %v", err)
	}
	if interrupted() {
		return 1, errInterrupted
	}

	gatewayIP, err := network.GatewayIP(sandboxNet.subnet)
	if err != nil {
		return 1, err
	}

	if dockerEnabled {
		instance.DinDEnabled = true
		instance.DinDVolume = "hole-sandbox-docker-data-" + instanceName
		// The mirror lives on past this sandbox — that is the point of it — and gets attached
		// to the sandbox network so the DinD daemon can reach it with no internet access. That
		// attachment is an unfiltered channel to Docker Hub, so it exists only for a sandbox
		// that allowed Hub itself; the mirror may well stay running for another project.
		switch {
		case !policy.AllowsDockerHub():
			logging.Warn("'%s' is not in network.allow, so the Docker Hub image cache is disabled — add it to "+
				"enable the cache. Hub pulls will fail unless you allowed Hub's endpoints directly.",
				network.DockerHubToken)
		case dindregistry.Ensure(containerEngine) && dindregistry.Attach(containerEngine, sandboxNet.name):
			instance.RegistryMirror = dindregistry.MirrorURL
		}
		if err := containerEngine.VolumeCreate(instance.DinDVolume, resourceLabels(instanceName, projectName)); err != nil {
			return 1, fmt.Errorf("create Docker-in-Docker volume: %w", err)
		}
		if err := store.Write(instance); err != nil {
			logging.Warn("could not update the instance registry: %v", err)
		}
	}

	buildContext, err := materializeBuildContext(runTmpDir, enabledAgents, setupScripts, host.Home)
	if err != nil {
		return 1, err
	}
	gatewayConfDir, err := writeGatewayArtifacts(runTmpDir, policy)
	if err != nil {
		return 1, err
	}
	prestartDir, hasPrestart, err := materializePrestartScripts(runTmpDir, hooks.Resolve(settings.Hooks.Prestart, host, opts.ProjectDir, "prestart"))
	if err != nil {
		return 1, err
	}

	startScripts, err := startScriptAgents(enabledAgents)
	if err != nil {
		return 1, err
	}
	claudeHostConfigDir, claudeProbe := prepareClaudeHostConfig(runTmpDir, host, settings, opts, policy,
		dockerEnabled, enabledAgents)

	if err := ensureWorktreePool(gitLayout.Pool); err != nil {
		return 1, err
	}

	// Offered to the generator, which asks the engine only when there is a directory to mask; the
	// probe after the gateway can still revoke it.
	maskVolume := maskVolumePrefix + instanceName

	in := composeInput{
		instanceName:   instanceName,
		projectName:    projectName,
		runTmpDir:      runTmpDir,
		buildContext:   buildContext,
		gatewayConfDir: gatewayConfDir,
		prestartDir:    prestartDir,
		hasPrestart:    hasPrestart,
		sandboxNetwork: sandboxNet,
		internetNet:    internetNet,
		gatewayIP:      gatewayIP,
		imageRef:       imageIdentity.Reference(),
		gatewayImage:   gatewayImage,
		settings:       settings,
		globalExclude:  globalSettings.Files.Exclude,
		host:           host,
		startupAgent:   startupAgent,
		enabledAgents:  enabledAgents,
		policy:         policy,
		dockerEnabled:  dockerEnabled,
		dindVolume:     instance.DinDVolume,
		maskVolume:     maskVolume,
		subpathUnsupported: func() string {
			return subpathUnsupportedReason(containerEngine)
		},
		registryMirror: instance.RegistryMirror,
		gitLayout:      gitLayout,
		interactive:    engine.IsTerminal(os.Stdin),
		opts:           opts,
	}
	if claudeHostConfigDir != "" {
		in.agentDataDirs = map[string]string{"claude": claudeHostConfigDir}
	}
	composeFile, masks, err := generateCompose(in)
	if err != nil {
		return 1, err
	}
	// Reported here and not on the tmpfs regeneration below, which has the same inputs.
	reportSkippedExclusions(masks.skipped, opts.ShowIgnoredExcludePaths)
	switch {
	case len(masks.subpaths) == 0:
		// No directory is excluded, so neither the volume nor the warning is needed.
	case masks.fallbackReason != "":
		warnTmpfsFallback(containerEngine, masks.fallbackReason)
	default:
		// Created after the networks and once the instance is registered, like the DinD volume,
		// so GC cannot mistake it for an orphan of a dead sandbox.
		instance.MaskVolume = maskVolume
		if err := containerEngine.VolumeCreate(maskVolume, resourceLabels(instanceName, projectName)); err != nil {
			return 1, fmt.Errorf("create mask volume: %w", err)
		}
		if err := store.Write(instance); err != nil {
			logging.Warn("could not update the instance registry: %v", err)
		}
	}

	output := newComposeOutput(hookLogDir, opts.Debug || os.Getenv("HOLE_BUILD_PROGRESS") == "plain",
		setupScriptFileNames(setupScripts))
	defer output.close()

	logging.Info("Starting network gateway...")
	if buildFailed, err := output.up(containerEngine, instanceName, composeFile, runTmpDir, opts.Rebuild, "gateway"); err != nil {
		if !buildFailed {
			reportServiceStartFailure(containerEngine, instanceName, "gateway")
		}
		return 1, err
	}
	if interrupted() {
		return 1, errInterrupted
	}

	// After the gateway (its image provably exists now, and the helper ships inside it),
	// before the agent — so the agent never runs a moment without working egress.
	if err := applyBridgeNetfilterFix(containerEngine, store, instance, settings, sandboxNet.name, gatewayImage); err != nil {
		return 1, err
	}

	// After the gateway, whose image the helpers run over, and before any service mounts a subpath.
	if instance.MaskVolume != "" {
		if err := prepareMaskVolume(containerEngine, gatewayImage, instanceName, instance.MaskVolume,
			masks.subpaths, host.BuildUID()+":"+host.BuildGID(), filepath.Join(host.HoleDir(), subpathProbeFile)); err != nil {
			warnTmpfsFallback(containerEngine, err.Error())
			// The gateway's own definition is the same in both files, so compose leaves it running.
			in.maskVolume = ""
			if composeFile, masks, err = generateCompose(in); err != nil {
				return 1, err
			}
			if err := containerEngine.VolumeRemove(instance.MaskVolume); err != nil {
				logging.Warn("could not remove mask volume %s: %v", instance.MaskVolume, err)
			} else {
				instance.MaskVolume = ""
				if err := store.Write(instance); err != nil {
					logging.Warn("could not update the instance registry: %v", err)
				}
			}
		}
	}

	if dockerEnabled {
		dockerService, sidecarMode := "docker", "privileged"
		if settings.Container.DockerRootless {
			dockerService, sidecarMode = "docker-route", "unprivileged"
		}
		logging.Info("Starting Docker-in-Docker sidecar (%s)...", sidecarMode)
		if _, err := output.up(containerEngine, instanceName, composeFile, runTmpDir, opts.Rebuild, dockerService); err != nil {
			// Both services wait on the gateway's healthcheck, so a failure here is more often
			// the gateway's than the service's own — report it first, and report both.
			reportServiceStartFailure(containerEngine, instanceName, "gateway")
			reportServiceStartFailure(containerEngine, instanceName, "docker")
			if settings.Container.DockerRootless {
				reportServiceStartFailure(containerEngine, instanceName, "docker-route")
			}
			return 1, err
		}
		if settings.Container.DockerRootless {
			if err := waitRootlessReady(containerEngine, instanceName, interrupted); err != nil {
				reportServiceStartFailure(containerEngine, instanceName, "docker")
				reportServiceStartFailure(containerEngine, instanceName, "docker-route")
				return 1, err
			}
		}
		if interrupted() {
			return 1, errInterrupted
		}
	}

	logging.Info("Starting %s agent...", opts.Agent)
	logging.Line()
	if buildFailed, err := output.up(containerEngine, instanceName, composeFile, runTmpDir, opts.Rebuild, "agent"); err != nil {
		// A failed image build has already been reported from its own output, and there is no
		// agent container whose logs could add anything.
		if !buildFailed {
			reportServiceStartFailure(containerEngine, instanceName, "gateway")
			reportServiceStartFailure(containerEngine, instanceName, "agent")
		}
		return 1, err
	}
	if interrupted() {
		return 1, errInterruptedBeforeAttach
	}

	agentContainer := instanceName + "-agent-1"
	// Checked once, as soon as the container is up and before the terminal is attached. The agent
	// process is already running at this point — compose starts it — so this is not a gate in
	// front of it, but it is as early as the container's mount table can be read at all. An
	// exclusion the runtime failed to apply means the agent can read what the settings hide, so
	// the deferred teardown must destroy the sandbox rather than the CLI carry on. The sidecar is
	// checked too — its mirrored mounts are what keeps the daemon from being used to read around
	// the agent's own.
	if err := verifyMasks(containerEngine, agentContainer, masks.targets); err != nil {
		return 1, err
	}
	if dockerEnabled {
		if err := verifyMasks(containerEngine, instanceName+"-docker-1", masks.targets); err != nil {
			return 1, err
		}
	}

	// Before the phase write: a failed agent start script (claude's merges the MCP servers the user
	// asked for) tears the sandbox down, and a sandbox about to be torn down must not be reported as
	// running.
	if err := checkAgentStart(containerEngine, agentContainer, startScripts); err != nil {
		return 1, err
	}
	checkClaudeHostConfig(containerEngine, agentContainer, claudeProbe)

	// Before collectImages, which can take seconds and must not delay the status callers poll.
	recordPhase(store, instance, state.PhaseRunning)

	// Only now that a working image exists: a failed build must not have removed the previous
	// one first.
	collectImages(containerEngine, projectName, imageIdentity, gatewayImage)

	logging.Info("Attaching to %s agent...", opts.Agent)
	logging.Line()

	return attach(containerEngine, agentContainer), nil
}

// notifySignals registers the run-wide signals on a buffered channel. From then on the runtime
// no longer applies the default action (immediate exit), and a signal that arrives before
// watchSignals starts consuming waits in the channel.
func notifySignals() chan os.Signal {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	return signals
}

// watchSignals consumes the run-wide signals. It covers the whole start — including the image
// build, where a Ctrl-C would otherwise kill the process before any resource was removed. The
// signal is recorded for Start's interruption checkpoints, the instance is marked stopping, and
// stopping the agent container ends an active attach, so every phase ends up on the same
// teardown path.
//
// A second Ctrl-C cannot interrupt teardown half-way, because the default action no longer
// applies. Immunity to a *killed* CLI is the detached watchdog's job.
//
// It takes the instance name, not the instance: the struct belongs to the main goroutine.
func watchSignals(signals chan os.Signal, containerEngine *engine.Engine, store *state.Store,
	instanceName string, signalled *atomic.Int32) {
	go func() {
		sig, ok := <-signals
		if !ok {
			return
		}
		signalled.Store(int32(exitCodeForSignal(sig)))
		logging.Line()
		logging.Warn("received %s, destroying sandbox...", sig)
		markStopping(store, instanceName)
		// Stopping the agent container ends an active attach; the interrupted step then
		// returns and the normal deferred teardown runs.
		_ = containerEngine.ContainerStop(instanceName + "-agent-1")
	}()
}

// markStopping records the stopping status under the teardown lock, so the marker can never be
// created after Teardown deregistered the instance. A busy lock means a teardown is running,
// which marks stopping itself; not waiting for it keeps the agent stop that follows immediate.
func markStopping(store *state.Store, instanceName string) {
	unlock, busy := tryLockInstance(store.LockPath(instanceName))
	if busy {
		return
	}
	defer unlock()
	if store.Exists(instanceName) {
		store.MarkStopping(instanceName)
	}
}

// recordPhase writes a phase under the instance's teardown lock and only while the instance is
// still registered: a watchdog that already tore the sandbox down must not have it re-created.
// It never waits for the lock: a concurrent `hole modify` may hold it briefly, and the watchdog's
// grace fallback may be tearing down a stopped agent, in which case waiting would make attach
// find the container gone and lose its exit code.
func recordPhase(store *state.Store, instance *state.Instance, phase string) {
	unlock, busy := tryLockInstance(store.LockPath(instance.InstanceName))
	if busy {
		return
	}
	defer unlock()
	if !store.Exists(instance.InstanceName) {
		return
	}
	instance.Phase = phase
	if err := store.Write(instance); err != nil {
		logging.Warn("could not update the instance registry: %v", err)
	}
}

// claimInstanceID rejects a caller-chosen ID that a live sandbox already uses, in any project,
// before anything is created.
//
// Two concurrent starts with the same ID in different projects can both pass this check; the
// same project is guarded by the liveness lock in Start. Callers generate random IDs, so the
// cross-project race needs deliberate misuse.
func claimInstanceID(store *state.Store, instanceID, instanceName string) error {
	instances, err := store.List()
	if err != nil {
		return fmt.Errorf("check instance ID '%s': %w", instanceID, err)
	}
	for _, instance := range instances {
		if instance.InstanceID != instanceID {
			continue
		}
		if !store.Abandoned(instance) {
			return fmt.Errorf("instance ID '%s' is already in use by %s", instanceID, instance.ProjectPath)
		}
		// Overwriting its state file would lose the record of its resources; an abandoned
		// instance of another project shares no name with this one and is left to GC.
		if instance.InstanceName == instanceName {
			return fmt.Errorf("instance ID '%s' has leftovers of an abandoned sandbox; run 'hole list' to clean them up", instanceID)
		}
	}
	return nil
}

// exitCodeForSignal returns the conventional 128+signal exit code.
func exitCodeForSignal(sig os.Signal) int {
	switch sig {
	case syscall.SIGINT:
		return 130
	case syscall.SIGTERM:
		return 143
	case syscall.SIGHUP:
		return 129
	default:
		return 1
	}
}

// attach connects the terminal to the agent container and reports the exit code the CLI
// should use.
func attach(containerEngine *engine.Engine, container string) int {
	err := containerEngine.Attach(container)
	// The container's own status wins over the attach client's, and is checked first — on the
	// clean path too, because podman's attach exits 0 whatever the container did, so a client
	// that succeeded is no evidence the agent did. An agent whose command finishes before the
	// attach lands makes the runtime refuse with "cannot attach to a stopped container" and
	// exit 1 — indistinguishable, from the client's exit code alone, from an agent that
	// genuinely exited 1. Where both are available they agree, so consulting the container
	// costs nothing and is right in the case they differ.
	if !containerEngine.ContainerRunning(container) {
		if code, ok := containerEngine.ContainerExitCode(container); ok {
			return code
		}
	}
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	logging.Warn("attach to %s failed: %v", container, err)
	return 1
}

// projectSettingsFile is the in-repo project settings path, which HOLE_PROJECT_SETTINGS_FILE
// may replace for the main project (see hostenv.Host.ProjectSettingsFile).
func projectSettingsFile(projectDir string) string {
	return filepath.Join(projectDir, ".hole", "settings.json")
}

// settingsDocuments is the outcome of loading the settings files for one run.
type settingsDocuments struct {
	// merged is the effective document: global, project and the selected profile chain.
	merged config.Document
	// globalOnly is the same pipeline over the global file alone, the baseline the image
	// scope decision compares against.
	globalOnly config.Document
	// project is the project file exactly as read — the input to the trust gate, which must
	// see what the repository asks for and not what the merge produced.
	project config.Document
	// files are the documents that contributed, which `hole list` reports.
	files []string
}

// loadSettingsDocument validates and merges the settings documents.
//
// With a profile selected, its inheritance chain is expanded across both files first, so a
// project profile can extend a globally-defined one and vice versa.
func loadSettingsDocument(host hostenv.Host, projectDir, profile string) (settingsDocuments, error) {
	globalPath := host.GlobalSettingsFile()
	projectPath := host.ProjectSettingsFile(projectDir)
	projectLabel := "project settings (.hole/settings.json)"
	// The override replaces the in-repo file entirely, its files.exclude included, so a human
	// running the command by hand must see that the repository's own file was skipped.
	if inRepo := projectSettingsFile(projectDir); projectPath != inRepo {
		projectLabel = fmt.Sprintf("project settings (HOLE_PROJECT_SETTINGS_FILE %s)", projectPath)
		if _, err := os.Stat(inRepo); err == nil {
			logging.Info("ignoring %s: project settings come from HOLE_PROJECT_SETTINGS_FILE (%s)", inRepo, projectPath)
		}
	}

	globalDoc, err := config.LoadAndValidate(globalPath, fmt.Sprintf("global settings (%s)", globalPath))
	if err != nil {
		return settingsDocuments{}, err
	}
	projectDoc, err := config.LoadAndValidate(projectPath, projectLabel)
	if err != nil {
		return settingsDocuments{}, err
	}

	documents := settingsDocuments{project: projectDoc}
	if globalDoc != nil {
		documents.files = append(documents.files, globalPath)
	}
	if projectDoc != nil {
		documents.files = append(documents.files, projectPath)
	}
	// An empty chain degenerates to the plain two-way merge, and going through
	// MergeWithProfile keeps the argument-vector handling that plain Merge would dedup away.
	if profile == "" {
		documents.merged = config.MergeWithProfile(globalDoc, projectDoc, nil)
		documents.globalOnly = config.MergeWithProfile(globalDoc, nil, nil)
		return documents, nil
	}

	// A requested profile that no file defines is fatal: running with the base permissions
	// instead of the ones the profile grants would be a silent, wrong sandbox.
	chain, err := config.ResolveChain(globalDoc, projectDoc, profile)
	if err != nil {
		return settingsDocuments{}, err
	}
	logging.Debug("profile chain: %s", strings.Join(chain, " -> "))

	// The global-only baseline keeps the profile applied: a *global* profile is still global,
	// so a profile that only adds runtime settings keeps the shared image.
	documents.merged = config.MergeWithProfile(globalDoc, projectDoc, chain)
	documents.globalOnly = config.MergeWithProfile(globalDoc, nil, chain)
	return documents, nil
}

// basePolicy is the allow list a sandbox starts with, in the canonical form state records.
type basePolicy struct {
	allow       []state.SourcedEntry
	hostGateway []string
}

// buildPolicy folds every allow-list source into the gateway policy: each enabled agent's
// built-in entries plus the user's (1.x) whitelist keys, translated into the host×ports
// model. It also returns the entries with their sources, for `hole modify`.
func buildPolicy(settings *config.Settings, enabledAgents []*agents.Agent, unrestricted bool) (network.Policy, basePolicy, error) {
	var entries []network.Entry
	base := basePolicy{allow: []state.SourcedEntry{}}
	for _, agent := range enabledAgents {
		content, err := agent.AllowFile()
		if err != nil {
			return network.Policy{}, basePolicy{}, err
		}
		parsed, err := network.ParseAllowFile(content, fmt.Sprintf("agent '%s' allow.txt", agent.Name))
		if err != nil {
			return network.Policy{}, basePolicy{}, err
		}
		entries = append(entries, parsed...)
		for _, entry := range parsed {
			base.allow = append(base.allow, state.SourcedEntry{Entry: entry.String(), Source: sourceAgentPrefix + agent.Name})
		}
	}

	for _, raw := range settings.Network.Allow {
		entry, err := network.ParseEntry(raw)
		if err != nil {
			return network.Policy{}, basePolicy{}, err
		}
		entries = append(entries, entry)
		base.allow = append(base.allow, state.SourcedEntry{Entry: entry.String(), Source: SourceSettings})
	}

	var hostGateway []network.HostGatewayDomain
	for _, raw := range settings.Network.HostGatewayDomains {
		parsed, err := network.ParseHostGatewayDomain(raw)
		if err != nil {
			return network.Policy{}, basePolicy{}, err
		}
		if parsed.Domain == "localhost" || parsed.Domain == "127.0.0.1" {
			logging.Warn("hostGatewayDomains entry '%s' cannot work: inside the container that name is "+
				"the container itself. Use 'host.internal:%d' instead.", raw, parsed.Ports[0])
		}
		hostGateway = append(hostGateway, parsed)
		base.hostGateway = append(base.hostGateway, parsed.String())
	}

	return network.BuildPolicy(entries, nil, hostGateway, unrestricted), base, nil
}

// resolveImage decides which image the run uses: the shared one, or a project-specific one.
//
// The global-only configuration is the same document pipeline run over the global file alone
// (with the selected profile still applied — a global profile is still global). Reusing the
// exact code paths the build uses is what keeps the scope decision and the actual build
// context from diverging.
func resolveImage(projectName string, merged, globalOnly *config.Settings, registry *agents.Registry,
	enabledAgents []*agents.Agent, host hostenv.Host, projectDir string, setupScripts []hooks.Script) (image.Identity, error) {

	hostIdentity := image.HostIdentity{
		Username: host.Username,
		Home:     host.Home,
		UID:      host.UID,
		GID:      host.GID,
	}
	buildInputs := assets.BuildInputsHash()

	mergedConfig, err := canonicalConfig(merged, registry, enabledAgents, setupScripts)
	if err != nil {
		return image.Identity{}, err
	}
	userAgentHashes, err := userAgentHashes(enabledAgents)
	if err != nil {
		return image.Identity{}, err
	}

	globalEnabled, err := registry.ResolveEnabledUnchecked(globalOnly.Container.EnabledAgents)
	if err != nil {
		// A global file naming an agent this machine no longer has must not break the run; the
		// merged configuration is what actually gets built.
		logging.Debug("global-only enabled agents could not be resolved: %v", err)
		globalEnabled = enabledAgents
	}
	globalConfig, err := canonicalConfig(globalOnly, registry, globalEnabled,
		hooks.Resolve(globalOnly.Hooks.Setup, host, projectDir, "setup"))
	if err != nil {
		return image.Identity{}, err
	}

	return image.Resolve(projectName,
		image.Manifest{Config: mergedConfig, Host: hostIdentity, BuildInputs: buildInputs, UserAgents: userAgentHashes},
		image.Manifest{Config: globalConfig, Host: hostIdentity, BuildInputs: buildInputs, UserAgents: userAgentHashes})
}

// canonicalConfig reduces settings to the configuration that determines image content.
func canonicalConfig(settings *config.Settings, _ *agents.Registry, enabledAgents []*agents.Agent,
	setupScripts []hooks.Script) (image.Config, error) {

	var setupShas []string
	for _, script := range setupScripts {
		content, err := script.Content()
		if err != nil {
			return image.Config{}, err
		}
		setupShas = append(setupShas, image.ContentSHA(content))
	}
	return image.Config{
		BaseImage:       settings.Container.BaseImage,
		EnabledAgents:   agents.EnabledNames(enabledAgents),
		Dependencies:    settings.Dependencies,
		SetupScriptShas: setupShas,
		AptMirrorsAMD64: settings.Container.AptMirrors.AMD64,
		AptMirrorsARM64: settings.Container.AptMirrors.ARM64,
	}, nil
}

func userAgentHashes(enabledAgents []*agents.Agent) ([]string, error) {
	var hashes []string
	for _, agent := range enabledAgents {
		if agent.Source != agents.SourceUser {
			continue
		}
		hash, err := hashAgentDir(agent)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, agent.Name+":"+hash)
	}
	return hashes, nil
}

// hashAgentDir digests a user agent's plugin files so editing one invalidates the image. Update-only
// files are left out: they are not part of the image.
func hashAgentDir(agent *agents.Agent) (string, error) {
	var parts []string
	err := fs.WalkDir(agent.Dir, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || assets.UpdateOnlyFile(path) {
			return nil
		}
		data, err := fs.ReadFile(agent.Dir, path)
		if err != nil {
			return err
		}
		parts = append(parts, path+":"+image.ContentSHA(data))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("hash user agent '%s': %w", agent.Name, err)
	}
	return image.ContentSHA([]byte(strings.Join(parts, "\n"))), nil
}

type allocatedNetwork struct {
	name   string
	subnet netip.Prefix
}

// createNetworks allocates and creates the two per-instance networks: the internal sandbox
// network the agent lives on, and the bridge network the gateway masquerades out of.
func createNetworks(containerEngine *engine.Engine, pool network.Pool, instanceName, projectName string) (allocatedNetwork, allocatedNetwork, error) {
	sandboxName := instanceName + "_sandbox"
	internetName := instanceName + "_internet"

	// A same-name network can only be a leftover of a crashed run with this instance ID.
	for _, name := range []string{sandboxName, internetName} {
		if containerEngine.NetworkExists(name) {
			logging.Warn("Removing stale network: %s", name)
			_ = containerEngine.NetworkRemove(name)
		}
	}

	var lastErr error
	for attempt := 0; attempt < allocationAttempts; attempt++ {
		infos, err := containerEngine.Networks()
		if err != nil {
			return allocatedNetwork{}, allocatedNetwork{}, fmt.Errorf("list existing networks: %w", err)
		}
		var used []netip.Prefix
		for _, info := range infos {
			used = append(used, info.Subnets...)
		}

		subnets, err := pool.Allocate(used, 2, attempt)
		if err != nil {
			return allocatedNetwork{}, allocatedNetwork{}, err
		}

		sandboxNet := allocatedNetwork{name: sandboxName, subnet: subnets[0]}
		internetNet := allocatedNetwork{name: internetName, subnet: subnets[1]}

		labels := resourceLabels(instanceName, projectName)
		if err := containerEngine.NetworkCreate(engine.NetworkOptions{
			Name: sandboxNet.name, Subnet: sandboxNet.subnet, Internal: true, Labels: labels,
		}); err != nil {
			lastErr = err
			logging.Debug("sandbox network allocation attempt %d failed: %v", attempt, err)
			continue
		}
		if err := containerEngine.NetworkCreate(engine.NetworkOptions{
			Name: internetNet.name, Subnet: internetNet.subnet, Labels: labels,
		}); err != nil {
			lastErr = err
			_ = containerEngine.NetworkRemove(sandboxNet.name)
			logging.Debug("internet network allocation attempt %d failed: %v", attempt, err)
			continue
		}
		logging.Debug("allocated subnets: sandbox=%s internet=%s", sandboxNet.subnet, internetNet.subnet)
		return sandboxNet, internetNet, nil
	}
	return allocatedNetwork{}, allocatedNetwork{}, fmt.Errorf(
		"could not allocate sandbox networks after %d attempts: %w", allocationAttempts, lastErr)
}

func resourceLabels(instanceName, projectName string) map[string]string {
	return map[string]string{
		engine.LabelManaged:  "true",
		engine.LabelInstance: instanceName,
		engine.LabelProject:  projectName,
	}
}

// materializeBuildContext writes the embedded image build context to disk: Dockerfile,
// entrypoint, the enabled agents' install scripts and bare-name wrappers, and the resolved setup
// scripts. sandboxHome is what `$HOME` expands to in the wrappers.
func materializeBuildContext(runTmpDir string, enabledAgents []*agents.Agent, setupScripts []hooks.Script, sandboxHome string) (string, error) {
	contextDir := filepath.Join(runTmpDir, "agent")
	if err := os.MkdirAll(contextDir, 0o755); err != nil {
		return "", fmt.Errorf("create build context: %w", err)
	}

	agentAssets := assets.Agents()
	for _, name := range []string{"Dockerfile", "entrypoint.sh", "apt-mirrors.sh"} {
		data, err := fs.ReadFile(agentAssets, name)
		if err != nil {
			return "", fmt.Errorf("read embedded %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(contextDir, name), data, 0o755); err != nil {
			return "", fmt.Errorf("write %s into build context: %w", name, err)
		}
	}

	for _, agent := range enabledAgents {
		agentDir := filepath.Join(contextDir, "agent-installs", agent.Name)
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			return "", fmt.Errorf("create build context for agent '%s': %w", agent.Name, err)
		}
		scripts, err := agent.InstallScripts()
		if err != nil {
			return "", err
		}
		for name, data := range scripts {
			if err := os.WriteFile(filepath.Join(agentDir, name), data, 0o755); err != nil {
				return "", fmt.Errorf("write install script for agent '%s': %w", agent.Name, err)
			}
		}
		onStart, err := agent.OnStartScript()
		if err != nil {
			return "", err
		}
		if onStart != nil {
			if err := os.WriteFile(filepath.Join(agentDir, "on-start.sh"), onStart, 0o755); err != nil {
				return "", fmt.Errorf("write on-start.sh for agent '%s': %w", agent.Name, err)
			}
		}
		bareCommand, err := agent.BareCommand()
		if err != nil {
			return "", err
		}
		if bareCommand != nil {
			// No .sh suffix, so none of the Dockerfile's install-*.sh loops picks it up.
			if err := os.WriteFile(filepath.Join(agentDir, "bare-command"), renderBareWrapper(bareCommand, sandboxHome), 0o755); err != nil {
				return "", fmt.Errorf("write bare-name wrapper for agent '%s': %w", agent.Name, err)
			}
		}
	}

	setupDir := filepath.Join(contextDir, "setup-scripts")
	if err := os.MkdirAll(setupDir, 0o755); err != nil {
		return "", fmt.Errorf("create setup script directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(setupDir, ".gitkeep"), nil, 0o644); err != nil {
		return "", fmt.Errorf("create setup script placeholder: %w", err)
	}
	names := setupScriptFileNames(setupScripts)
	for i, script := range setupScripts {
		content, err := script.Content()
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(setupDir, names[i]), content, 0o755); err != nil {
			return "", fmt.Errorf("write setup script into build context: %w", err)
		}
	}
	return contextDir, nil
}

// renderBareWrapper renders the POSIX sh script installed as ~/.local/bin/<agent>. Only $HOME
// is expanded: the wrapper is baked into the image, and a host variable's value would get into
// it without changing the image hash.
func renderBareWrapper(parts []string, sandboxHome string) []byte {
	homeReplacer := strings.NewReplacer("${HOME}", sandboxHome, "$HOME", sandboxHome)
	var script strings.Builder
	script.WriteString("#!/bin/sh\nexec")
	for _, part := range parts {
		script.WriteString(" '" + strings.ReplaceAll(homeReplacer.Replace(part), "'", `'\''`) + "'")
	}
	script.WriteString(" \"$@\"\n")
	return []byte(script.String())
}

// setupScriptFileNames are the names the setup scripts get in the build context, which the
// build's loop runs them by: numbered in order and ending in `.sh`, the loop's glob.
func setupScriptFileNames(setupScripts []hooks.Script) []string {
	names := make([]string, 0, len(setupScripts))
	for i, script := range setupScripts {
		name := fmt.Sprintf("%03d-%s", i+1, script.Name())
		if !strings.HasSuffix(name, ".sh") {
			name += ".sh"
		}
		names = append(names, name)
	}
	return names
}

// materializePrestartScripts copies prestart hooks into the run directory with numbered
// prefixes; the container entrypoint runs them in that order.
func materializePrestartScripts(runTmpDir string, scripts []hooks.Script) (string, bool, error) {
	dir := filepath.Join(runTmpDir, "prestart-scripts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", false, fmt.Errorf("create prestart script directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitkeep"), nil, 0o644); err != nil {
		return "", false, fmt.Errorf("create prestart script placeholder: %w", err)
	}
	for i, script := range scripts {
		content, err := script.Content()
		if err != nil {
			return "", false, err
		}
		name := fmt.Sprintf("%03d-%s", i+1, script.Name())
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o755); err != nil {
			return "", false, fmt.Errorf("write prestart script: %w", err)
		}
	}
	return dir, len(scripts) > 0, nil
}

// writeGatewayArtifacts materializes the gateway build context and its generated
// configuration files.
func writeGatewayArtifacts(runTmpDir string, policy network.Policy) (string, error) {
	buildDir := filepath.Join(runTmpDir, "gateway")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return "", fmt.Errorf("create gateway build context: %w", err)
	}
	gatewayAssets := assets.Gateway()
	for _, name := range []string{"Dockerfile", "entrypoint.sh", "hole-bridge-netfilter", "hole-gateway-apply", "hole-gateway-lib.sh"} {
		data, err := fs.ReadFile(gatewayAssets, name)
		if err != nil {
			return "", fmt.Errorf("read embedded gateway %s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(buildDir, name), data, 0o755); err != nil {
			return "", fmt.Errorf("write gateway %s: %w", name, err)
		}
	}

	confDir := filepath.Join(runTmpDir, "gateway-conf")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		return "", fmt.Errorf("create gateway config directory: %w", err)
	}
	artifacts, err := policy.Generate()
	if err != nil {
		return "", err
	}
	files := map[string]string{
		"Corefile":       artifacts.Corefile,
		"dnsmasq.conf":   artifacts.DnsmasqConf,
		"nftables.rules": artifacts.NftablesRule,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(confDir, name), []byte(content), 0o644); err != nil {
			return "", fmt.Errorf("write gateway %s: %w", name, err)
		}
	}
	return confDir, nil
}

func removeForRebuild(containerEngine *engine.Engine, agentImage, gatewayImage string) {
	logging.Info("Removing images before rebuild...")
	for _, reference := range []string{agentImage, gatewayImage} {
		if !containerEngine.ImageExists(reference) {
			continue
		}
		if err := containerEngine.ImageRemove(reference); err != nil {
			logging.Debug("could not remove image %s: %v", reference, err)
		}
	}
}

// worktreeMode resolves the git.worktreeLinks setting. Unset means off: mounting host
// directories the user never named has to be asked for, the way git.worktreePool already is.
// Anything outside the enum is rejected by schema validation long before this.
func worktreeMode(settings *config.Settings) worktree.LinkMode {
	switch settings.Git.WorktreeLinks {
	case string(worktree.LinkReadOnly):
		return worktree.LinkReadOnly
	case string(worktree.LinkReadWrite):
		return worktree.LinkReadWrite
	default:
		return worktree.LinkOff
	}
}

// ensureWorktreePool creates the pool directory the agent puts new worktrees in.
//
// It has to exist before compose runs, and be created here rather than by the daemon: a bind
// source the daemon creates is owned by root, and against a remote daemon a missing source
// silently resolves to an empty directory. Failing is right where warning is not — the agent
// would be told it has a pool and would write checkouts into a container-local directory that
// dies with the sandbox.
func ensureWorktreePool(pool string) error {
	if pool == "" {
		return nil
	}
	if info, err := os.Stat(pool); err == nil && !info.IsDir() {
		return fmt.Errorf("git worktree pool '%s' exists but is not a directory", pool)
	}
	if err := os.MkdirAll(pool, 0o755); err != nil {
		return fmt.Errorf("create git worktree pool '%s': %w", pool, err)
	}
	logging.Debug("git worktree pool: %s", pool)
	return nil
}

func containsAgent(list []*agents.Agent, name string) bool {
	for _, agent := range list {
		if agent.Name == name {
			return true
		}
	}
	return false
}

// startFailureLogLines is how much of a failed service's output is worth showing: enough for a
// crashing entrypoint, short enough that the compose error stays visible above it.
const startFailureLogLines = 20

// reportServiceStartFailure prints why a service did not come up. Compose reports only
// "dependency failed to start: container ... is unhealthy", which names the symptom and nothing
// else, and teardown removes the container moments later — so this is the one chance to read its
// output. Best-effort throughout: a diagnostic must never mask the error it is explaining.
func reportServiceStartFailure(containerEngine *engine.Engine, instanceName, service string) {
	container := fmt.Sprintf("%s-%s-1", instanceName, service)
	if probe := containerEngine.ContainerHealthProbeOutput(container); probe != "" {
		logging.Warn("%s healthcheck output: %s", service, probe)
	}
	logs, err := containerEngine.ContainerLogs(container)
	if err != nil {
		// The output is the runtime's own error message, not the container's; printing it as
		// container output would misattribute it.
		if !containerEngine.ContainerExists(container) {
			logging.Warn("the %s container no longer exists — it was removed during startup", service)
			return
		}
		logging.Debug("could not read %s logs: %v", container, err)
		return
	}
	logs = strings.TrimSpace(logs)
	if logs == "" {
		return
	}
	lines := strings.Split(logs, "\n")
	if len(lines) > startFailureLogLines {
		lines = lines[len(lines)-startFailureLogLines:]
	}
	logging.Warn("last output from the %s container:", service)
	for _, line := range lines {
		logging.Warn("  %s", line)
	}
}

// describeAgentImage renders the image for the start banner, with its in-place update history
// when it has one.
func describeAgentImage(identity image.Identity, info engine.ImageInfo, found bool) string {
	if !found {
		return identity.Describe()
	}
	generation := generationFromLabels(info.Size, info.Labels).describe()
	if generation == "" {
		return identity.Describe()
	}
	return identity.Describe() + " — " + generation
}

// agentUpdateCheckEnabled resolves container.agentUpdateCheck, which defaults to on.
func agentUpdateCheckEnabled(settings *config.Settings) bool {
	return settings.Container.AgentUpdateCheck == nil || *settings.Container.AgentUpdateCheck
}

// cachebustValue is a fresh value on rebuild so every Dockerfile layer after
// `ARG CACHEBUST` re-runs, and a constant otherwise so the cache is used.
func cachebustValue(rebuild bool) string {
	if rebuild {
		return strconv.FormatInt(time.Now().Unix(), 10)
	}
	return "1"
}

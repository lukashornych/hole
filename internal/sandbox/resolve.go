package sandbox

import (
	"fmt"
	"strings"

	"github.com/lukashornych/hole/v2/internal/agents"
	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/hostenv"
)

// ResolveSettings returns the merged settings document `hole start agent[:profile] projectDir`
// would run with, after the same settings and agent checks Start performs, without creating
// anything.
//
// The document is returned as merged, never decoded: values stay as written on disk, and keys
// the Go struct does not model survive. It may hold literal secrets, so callers must not log it.
func ResolveSettings(host hostenv.Host, projectDir, agent, profile string) (config.Document, error) {
	if err := host.ValidateSettingsFile(); err != nil {
		return nil, err
	}
	documents, err := loadSettingsDocument(host, projectDir, profile)
	if err != nil {
		return nil, err
	}
	// Only merged is decoded: globalOnly drives the image scope decision, which is not part of
	// this contract, and decoding it cannot fail where decoding merged succeeded.
	settings, err := config.Decode(documents.merged)
	if err != nil {
		return nil, err
	}
	if _, _, _, err := resolveAgents(host, settings, agent); err != nil {
		return nil, err
	}
	return documents.merged, nil
}

// resolveAgents loads the agent registry and checks that agentName is registered and enabled
// by settings.Container.EnabledAgents. Start and ResolveSettings share it so the two cannot
// disagree about which agent may run.
func resolveAgents(host hostenv.Host, settings *config.Settings, agentName string) (
	registry *agents.Registry, startupAgent *agents.Agent, enabled []*agents.Agent, err error) {
	registry, err = agents.Load(host.UserAgentsDir())
	if err != nil {
		return nil, nil, nil, err
	}
	startupAgent, err = registry.Resolve(agentName)
	if err != nil {
		return nil, nil, nil, err
	}
	enabled, err = registry.ResolveEnabled(settings.Container.EnabledAgents)
	if err != nil {
		return nil, nil, nil, err
	}
	if !containsAgent(enabled, startupAgent.Name) {
		return nil, nil, nil, fmt.Errorf(
			"agent '%s' is not in the enabled agents list (%s); configure it via container.enabledAgents in settings.json",
			startupAgent.Name, strings.Join(agents.EnabledNames(enabled), " "))
	}
	return registry, startupAgent, enabled, nil
}

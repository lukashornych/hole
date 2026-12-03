package config

import (
	"reflect"
	"testing"
)

func TestDecodeServerSelection(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    ServerSelection
		enabled bool
	}{
		{name: "true selects all", value: `true`, want: ServerSelection{All: true}, enabled: true},
		{name: "false selects none", value: `false`, want: ServerSelection{}, enabled: false},
		{name: "a list selects names", value: `["jira","context7"]`, want: ServerSelection{Names: []string{"jira", "context7"}}, enabled: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			settings, err := Decode(doc(t, `{"agents":{"claude":{"hostConfig":{"userMcpServers":`+test.value+`}}}}`))
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			got := settings.ClaudeHostConfig().UserMcpServers
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("decoded %+v, want %+v", got, test.want)
			}
			if got.Enabled() != test.enabled {
				t.Errorf("Enabled() = %v, want %v", got.Enabled(), test.enabled)
			}
		})
	}
}

func TestDecodeServerSelectionAbsent(t *testing.T) {
	settings, err := Decode(doc(t, `{"agents":{"claude":{"args":["-p"]}}}`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	hostConfig := settings.ClaudeHostConfig()
	if hostConfig.UserMcpServers.Enabled() || hostConfig.LocalMcpServers.Enabled() {
		t.Errorf("absent hostConfig decoded as enabled: %+v", hostConfig)
	}
	if (&Settings{}).ClaudeHostConfig().UserMcpServers.Enabled() {
		t.Error("settings without agents decoded as enabled")
	}
}

func TestDecodeRejectsMalformedServerSelection(t *testing.T) {
	for _, value := range []string{`"jira"`, `42`, `{"a":true}`} {
		if _, err := Decode(doc(t, `{"agents":{"claude":{"hostConfig":{"localMcpServers":`+value+`}}}}`)); err == nil {
			t.Errorf("selection %s was accepted", value)
		}
	}
}

// A project profile narrows a global `true` to a list, through the whole profile merge.
func TestServerSelectionThroughAProfile(t *testing.T) {
	settings := merged(t,
		`{"agents":{"claude":{"hostConfig":{"userMcpServers":true}}}}`,
		`{"profiles":{"p":{"agents":{"claude":{"hostConfig":{"userMcpServers":["jira"]}}}}}}`,
		"p")
	got := settings.ClaudeHostConfig().UserMcpServers
	if got.All || !reflect.DeepEqual(got.Names, []string{"jira"}) {
		t.Errorf("selection through a profile = %+v, want [jira]", got)
	}
}

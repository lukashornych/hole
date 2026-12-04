package config

import (
	"encoding/json"
	"reflect"
	"testing"
)

func doc(t *testing.T, raw string) Document {
	t.Helper()
	var out Document
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("invalid test document: %v", err)
	}
	return out
}

func TestMergeSemantics(t *testing.T) {
	tests := []struct {
		name    string
		global  string
		project string
		want    string
	}{
		{
			name:    "scalars: project wins",
			global:  `{"container":{"memoryLimit":"2g"}}`,
			project: `{"container":{"memoryLimit":"8g"}}`,
			want:    `{"container":{"memoryLimit":"8g"}}`,
		},
		{
			name:    "objects deep-merge",
			global:  `{"container":{"memoryLimit":"2g","docker":true}}`,
			project: `{"container":{"memoryLimit":"8g"}}`,
			want:    `{"container":{"memoryLimit":"8g","docker":true}}`,
		},
		{
			name:    "arrays concatenate global first",
			global:  `{"dependencies":["make"]}`,
			project: `{"dependencies":["gcc"]}`,
			want:    `{"dependencies":["make","gcc"]}`,
		},
		{
			name:    "arrays deduplicate preserving insertion order",
			global:  `{"dependencies":["make","gcc"]}`,
			project: `{"dependencies":["gcc","cmake"]}`,
			want:    `{"dependencies":["make","gcc","cmake"]}`,
		},
		{
			name:    "arrays of objects deduplicate by value",
			global:  `{"hooks":{"prestart":[{"script":"a.sh"}]}}`,
			project: `{"hooks":{"prestart":[{"script":"a.sh"},{"script":"b.sh"}]}}`,
			want:    `{"hooks":{"prestart":[{"script":"a.sh"},{"script":"b.sh"}]}}`,
		},
		{
			name:    "maps merge per key",
			global:  `{"files":{"include":{"~/.npmrc":"~/.npmrc"}}}`,
			project: `{"files":{"include":{"~/.gitconfig":"~/.gitconfig"}}}`,
			want:    `{"files":{"include":{"~/.npmrc":"~/.npmrc","~/.gitconfig":"~/.gitconfig"}}}`,
		},
		{
			// A higher-precedence file restating an include in object form opts it into the
			// Docker sidecar: the types differ, so the value is overwritten, not deep-merged.
			name:    "an include in object form overwrites the string shorthand",
			global:  `{"files":{"include":{"~/.m2/settings.xml":"~/.m2/settings.xml"}}}`,
			project: `{"files":{"include":{"~/.m2/settings.xml":{"path":"~/.m2/settings.xml","docker":true}}}}`,
			want:    `{"files":{"include":{"~/.m2/settings.xml":{"path":"~/.m2/settings.xml","docker":true}}}}`,
		},
		{
			name:    "the string shorthand overwrites an include in object form",
			global:  `{"files":{"include":{"~/.m2/settings.xml":{"path":"~/.m2/settings.xml","docker":true}}}}`,
			project: `{"files":{"include":{"~/.m2/settings.xml":"~/.m2/settings.xml"}}}`,
			want:    `{"files":{"include":{"~/.m2/settings.xml":"~/.m2/settings.xml"}}}`,
		},
		{
			name:    "type mismatch: project wins",
			global:  `{"libraries":{"/a":"/a"}}`,
			project: `{"libraries":{"/a":{"path":"/a","readwrite":true}}}`,
			want:    `{"libraries":{"/a":{"path":"/a","readwrite":true}}}`,
		},
		{
			name:    "empty project keeps global",
			global:  `{"dependencies":["make"]}`,
			project: `{}`,
			want:    `{"dependencies":["make"]}`,
		},
		{
			// An empty array contributes nothing, so the lower-precedence entries survive.
			name:    "explicit empty array overrides nothing away",
			global:  `{"network":{"allow":["example.com"]}}`,
			project: `{"network":{"allow":[]}}`,
			want:    `{"network":{"allow":["example.com"]}}`,
		},
		// agents.claude.hostConfig selections take true, false or a list, and need no special
		// case: the generic rules give the behaviour the setting documents.
		{
			name:    "mcp selection: lists concatenate",
			global:  `{"agents":{"claude":{"hostConfig":{"userMcpServers":["a"]}}}}`,
			project: `{"agents":{"claude":{"hostConfig":{"userMcpServers":["b"]}}}}`,
			want:    `{"agents":{"claude":{"hostConfig":{"userMcpServers":["a","b"]}}}}`,
		},
		{
			name:    "mcp selection: a list narrows true",
			global:  `{"agents":{"claude":{"hostConfig":{"userMcpServers":true}}}}`,
			project: `{"agents":{"claude":{"hostConfig":{"userMcpServers":["a"]}}}}`,
			want:    `{"agents":{"claude":{"hostConfig":{"userMcpServers":["a"]}}}}`,
		},
		{
			name:    "mcp selection: true widens a list",
			global:  `{"agents":{"claude":{"hostConfig":{"userMcpServers":["a"]}}}}`,
			project: `{"agents":{"claude":{"hostConfig":{"userMcpServers":true}}}}`,
			want:    `{"agents":{"claude":{"hostConfig":{"userMcpServers":true}}}}`,
		},
		{
			name:    "mcp selection: false switches a list off",
			global:  `{"agents":{"claude":{"hostConfig":{"localMcpServers":["a"]}}}}`,
			project: `{"agents":{"claude":{"hostConfig":{"localMcpServers":false}}}}`,
			want:    `{"agents":{"claude":{"hostConfig":{"localMcpServers":false}}}}`,
		},
		{
			name:    "mcp selection: false switches true off",
			global:  `{"agents":{"claude":{"hostConfig":{"localMcpServers":true}}}}`,
			project: `{"agents":{"claude":{"hostConfig":{"localMcpServers":false}}}}`,
			want:    `{"agents":{"claude":{"hostConfig":{"localMcpServers":false}}}}`,
		},
		{
			name:    "mcp selection: a list replaces false",
			global:  `{"agents":{"claude":{"hostConfig":{"localMcpServers":false}}}}`,
			project: `{"agents":{"claude":{"hostConfig":{"localMcpServers":["a"]}}}}`,
			want:    `{"agents":{"claude":{"hostConfig":{"localMcpServers":["a"]}}}}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := Merge(doc(t, test.global), doc(t, test.project))
			want := doc(t, test.want)
			if !reflect.DeepEqual(map[string]any(got), map[string]any(want)) {
				gotJSON, _ := json.Marshal(got)
				t.Errorf("Merge() = %s, want %s", gotJSON, test.want)
			}
		})
	}
}

func TestMergeNilDocuments(t *testing.T) {
	if got := Merge(nil, nil); len(got) != 0 {
		t.Errorf("merging two missing files should yield an empty document, got %v", got)
	}
	got := Merge(nil, doc(t, `{"dependencies":["make"]}`))
	if !reflect.DeepEqual(got["dependencies"], []any{"make"}) {
		t.Errorf("project-only merge lost data: %v", got)
	}
}

func TestMergeDoesNotMutateInputs(t *testing.T) {
	global := doc(t, `{"dependencies":["make"],"container":{"docker":true}}`)
	project := doc(t, `{"dependencies":["gcc"]}`)
	_ = Merge(global, project)

	if deps := global["dependencies"].([]any); len(deps) != 1 {
		t.Errorf("global document was mutated: %v", deps)
	}
	if deps := project["dependencies"].([]any); len(deps) != 1 {
		t.Errorf("project document was mutated: %v", deps)
	}
}

func TestDecodeLibraryForms(t *testing.T) {
	settings, err := Decode(doc(t, `{
	  "libraries": {
	    "/host/a": "/container/a",
	    "/host/b": {"path": "/container/b", "readwrite": true}
	  }
	}`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if lib := settings.Libraries["/host/a"]; lib.Path != "/container/a" || lib.ReadWrite {
		t.Errorf("string library form decoded as %+v, want read-only /container/a", lib)
	}
	if lib := settings.Libraries["/host/b"]; lib.Path != "/container/b" || !lib.ReadWrite {
		t.Errorf("object library form decoded as %+v", lib)
	}
}

func TestDecodeIncludeForms(t *testing.T) {
	settings, err := Decode(doc(t, `{
	  "files": {
	    "include": {
	      "~/.npmrc": "~/.npmrc",
	      "~/.m2/settings.xml": {"path": "~/.m2/settings.xml", "docker": true},
	      "~/.gitconfig": {"path": "~/.gitconfig"}
	    }
	  }
	}`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if entry := settings.Files.Include["~/.npmrc"]; entry.Path != "~/.npmrc" || entry.Docker {
		t.Errorf("string include form decoded as %+v, want agent-only ~/.npmrc", entry)
	}
	if entry := settings.Files.Include["~/.m2/settings.xml"]; entry.Path != "~/.m2/settings.xml" || !entry.Docker {
		t.Errorf("flagged include form decoded as %+v", entry)
	}
	if entry := settings.Files.Include["~/.gitconfig"]; entry.Path != "~/.gitconfig" || entry.Docker {
		t.Errorf("object include without the flag decoded as %+v", entry)
	}
}

func TestDecodeRejectsMalformedInclude(t *testing.T) {
	for _, value := range []string{"42", "[\"~/.npmrc\"]"} {
		if _, err := Decode(doc(t, `{"files":{"include":{"~/.npmrc":`+value+`}}}`)); err == nil {
			t.Errorf("include value %s was accepted", value)
		}
	}
}

func TestDecodeNetworkAllow(t *testing.T) {
	settings, err := Decode(doc(t, `{"network":{"allow":["api.github.com","db.example.com:5432"],"subnetPool":"10.222.0.0/16"}}`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(settings.Network.Allow, []string{"api.github.com", "db.example.com:5432"}) {
		t.Errorf("allow = %v", settings.Network.Allow)
	}
	if settings.Network.SubnetPool != "10.222.0.0/16" {
		t.Errorf("subnetPool = %q", settings.Network.SubnetPool)
	}
}

func TestDecodeSetupHookIsAnArray(t *testing.T) {
	settings, err := Decode(doc(t, `{"hooks":{"setup":[{"script":"a.sh"},{"script":".hole/setup.d/*.sh"}]}}`))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(settings.Hooks.Setup) != 2 || settings.Hooks.Setup[1].Script != ".hole/setup.d/*.sh" {
		t.Errorf("setup hooks = %+v", settings.Hooks.Setup)
	}
}

func TestSortedKeysIsDeterministic(t *testing.T) {
	input := map[string]string{"b": "", "a": "", "c": ""}
	want := []string{"a", "b", "c"}
	for i := 0; i < 10; i++ {
		if got := SortedKeys(input); !reflect.DeepEqual(got, want) {
			t.Fatalf("SortedKeys = %v, want %v", got, want)
		}
	}
}

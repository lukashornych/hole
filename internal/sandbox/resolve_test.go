package sandbox

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/internal/config"
	"github.com/lukashornych/hole/v2/internal/hostenv"
)

// snapshotTree lists every path under root, so a test can prove nothing was created.
func snapshotTree(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	return paths
}

func TestResolveSettings(t *testing.T) {
	type files struct {
		global, project, projectOverride string
		// globalOverride is written to a file outside home and set as HOLE_SETTINGS_FILE.
		globalOverride string
		// userAgents maps a directory under ~/.hole/agents to the files it holds.
		userAgents map[string]map[string]string
	}
	tests := map[string]struct {
		files   files
		agent   string
		profile string
		// relativeGlobalOverride / missingGlobalOverride exercise ValidateSettingsFile.
		relativeGlobalOverride bool
		missingGlobalOverride  bool
		want                   string
		wantErrPart            string
		wantErrAs              any
	}{
		"no settings files at all": {
			agent: "claude",
			want:  `{}`,
		},
		"global only": {
			files: files{global: `{"dependencies":["git"],"environment":{"A":"1"}}`},
			agent: "claude",
			want:  `{"dependencies":["git"],"environment":{"A":"1"}}`,
		},
		"project only": {
			files: files{project: `{"dependencies":["make"]}`},
			agent: "claude",
			want:  `{"dependencies":["make"]}`,
		},
		"both: objects deep-merge, arrays concat and dedup, project scalar wins": {
			files: files{
				global:  `{"dependencies":["git","make"],"environment":{"A":"g","B":"g"},"container":{"memoryLimit":"4g"}}`,
				project: `{"dependencies":["make","jq"],"environment":{"B":"p"},"container":{"memoryLimit":"8g"}}`,
			},
			agent: "claude",
			want:  `{"container":{"memoryLimit":"8g"},"dependencies":["git","make","jq"],"environment":{"A":"g","B":"p"}}`,
		},
		"agent args concatenate without dedup": {
			files: files{
				global:  `{"agents":{"claude":{"args":["--verbose"]}}}`,
				project: `{"agents":{"claude":{"args":["--verbose","--model","x"]}}}`,
			},
			agent: "claude",
			want:  `{"agents":{"claude":{"args":["--verbose","--verbose","--model","x"]}}}`,
		},
		"empty agent args stay an empty array": {
			files: files{project: `{"agents":{"claude":{"args":[]}}}`},
			agent: "claude",
			want:  `{"agents":{"claude":{"args":[]}}}`,
		},
		"apt mirrors put the project first": {
			files: files{
				global:  `{"container":{"aptMirrors":{"amd64":["http://global/","http://shared/"]}}}`,
				project: `{"container":{"aptMirrors":{"amd64":["http://shared/","http://project/"]}}}`,
			},
			agent: "claude",
			want:  `{"container":{"aptMirrors":{"amd64":["http://shared/","http://project/","http://global/"]}}}`,
		},
		// Order follows MergeWithProfile: global base, global overlays, project base, project overlays.
		"global profile extends a project profile; profiles key stripped": {
			files: files{
				global:  `{"$schema":"https://example.com/s.json","profiles":{"research":{"extends":["base"],"dependencies":["research"]}}}`,
				project: `{"dependencies":["project"],"profiles":{"base":{"dependencies":["base"]}}}`,
			},
			agent:   "claude",
			profile: "research",
			want:    `{"$schema":"https://example.com/s.json","dependencies":["research","project","base"]}`,
		},
		"values are returned verbatim, unexpanded": {
			files: files{project: `{"environment":{"TOKEN":"$SECRET_TOKEN","P":"~/x"},"files":{"include":{"~/x":"$HOME/y"}}}`},
			agent: "claude",
			want:  `{"environment":{"P":"~/x","TOKEN":"$SECRET_TOKEN"},"files":{"include":{"~/x":"$HOME/y"}}}`,
		},
		"HOLE_PROJECT_SETTINGS_FILE replaces the in-repo file": {
			files: files{
				project:         `{"dependencies":["in-repo"]}`,
				projectOverride: `{"dependencies":["override"]}`,
			},
			agent: "claude",
			want:  `{"dependencies":["override"]}`,
		},
		"HOLE_SETTINGS_FILE replaces the global file": {
			files: files{
				global:         `{"dependencies":["default"]}`,
				globalOverride: `{"dependencies":["override"]}`,
			},
			agent: "claude",
			want:  `{"dependencies":["override"]}`,
		},
		"unknown profile": {
			files:     files{project: `{"profiles":{"docker":{}}}`},
			agent:     "claude",
			profile:   "nope",
			wantErrAs: new(*config.UnknownProfileError),
		},
		"extends cycle": {
			files:       files{project: `{"profiles":{"a":{"extends":["b"]},"b":{"extends":["a"]}}}`},
			agent:       "claude",
			profile:     "a",
			wantErrPart: "cycle",
		},
		"invalid JSON in the global file": {
			files:       files{global: `{"dependencies":`},
			agent:       "claude",
			wantErrPart: "global settings (",
		},
		"invalid JSON in the project file": {
			files:       files{project: `{"dependencies":`},
			agent:       "claude",
			wantErrPart: "project settings (.hole/settings.json)",
		},
		"schema violation in the global file": {
			files:       files{global: `{"noSuchKey":true}`},
			agent:       "claude",
			wantErrPart: "global settings (",
		},
		"removed key in the global file": {
			files:       files{global: `{"network":{"domainWhitelist":["example.com"]}}`},
			agent:       "claude",
			wantErrAs:   new(*config.MigrationError),
			wantErrPart: "global settings (",
		},
		"schema violation in the project file": {
			files:       files{project: `{"noSuchKey":true}`},
			agent:       "claude",
			wantErrPart: "project settings (.hole/settings.json)",
		},
		"removed key in the project file": {
			files:       files{project: `{"network":{"domainWhitelist":["example.com"]}}`},
			agent:       "claude",
			wantErrAs:   new(*config.MigrationError),
			wantErrPart: "project settings (.hole/settings.json)",
		},
		"relative HOLE_SETTINGS_FILE": {
			relativeGlobalOverride: true,
			agent:                  "claude",
			wantErrPart:            "HOLE_SETTINGS_FILE",
		},
		"missing HOLE_SETTINGS_FILE": {
			missingGlobalOverride: true,
			agent:                 "claude",
			wantErrPart:           "HOLE_SETTINGS_FILE",
		},
		"unknown agent": {
			agent:       "nope",
			wantErrPart: "invalid agent 'nope'; available agents:",
		},
		"invalid agent name": {
			agent:       "Bad_Name",
			wantErrPart: "invalid agent 'Bad_Name' (expected",
		},
		"empty agent": {
			agent:       "",
			wantErrPart: "no agent given",
		},
		"enabledAgents lists an unknown agent": {
			files:       files{project: `{"container":{"enabledAgents":["claude","ghost"]}}`},
			agent:       "claude",
			wantErrPart: "container.enabledAgents lists unknown agent 'ghost'",
		},
		"user agent colliding with a builtin": {
			files:       files{userAgents: map[string]map[string]string{"claude": {"command.json": `{"command":["x"]}`}}},
			agent:       "claude",
			wantErrPart: "collides with the builtin agent",
		},
		"user agent directory with an invalid name": {
			files:       files{userAgents: map[string]map[string]string{"Bad_Name": {"command.json": `{"command":["x"]}`}}},
			agent:       "claude",
			wantErrPart: "is not a valid agent name",
		},
		"enabled user agent with inconsistent update files": {
			files: files{
				project:    `{"container":{"enabledAgents":["claude","mine"]}}`,
				userAgents: map[string]map[string]string{"mine": {"update-user.sh": "#!/bin/sh\n"}},
			},
			agent:       "claude",
			wantErrPart: "agent 'mine' has an update script but no version.json",
		},
		"agent not enabled": {
			files:       files{project: `{"container":{"enabledAgents":["codex"]}}`},
			agent:       "claude",
			wantErrPart: "agent 'claude' is not in the enabled agents list (codex)",
		},
		"agent enabled only by a profile, profile not selected": {
			files:       files{project: `{"container":{"enabledAgents":["codex"]},"profiles":{"both":{"container":{"enabledAgents":["claude"]}}}}`},
			agent:       "claude",
			wantErrPart: "is not in the enabled agents list",
		},
		"agent enabled only by a profile, profile selected": {
			files:   files{project: `{"container":{"enabledAgents":["codex"]},"profiles":{"both":{"container":{"enabledAgents":["claude"]}}}}`},
			agent:   "claude",
			profile: "both",
			want:    `{"container":{"enabledAgents":["codex","claude"]}}`,
		},
		"enabled user agent": {
			files: files{
				project:    `{"container":{"enabledAgents":["mine"]}}`,
				userAgents: map[string]map[string]string{"mine": {"command.json": `{"command":["mine"]}`}},
			},
			agent: "mine",
			want:  `{"container":{"enabledAgents":["mine"]}}`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			projectDir := t.TempDir()
			outside := t.TempDir()
			host := hostenv.Host{Home: home}

			if tc.files.global != "" {
				writeFile(t, host.GlobalSettingsFile(), tc.files.global)
			}
			if tc.files.project != "" {
				writeFile(t, projectSettingsFile(projectDir), tc.files.project)
			}
			if tc.files.projectOverride != "" {
				host.ProjectSettingsOverride = filepath.Join(outside, "project-override.json")
				writeFile(t, host.ProjectSettingsOverride, tc.files.projectOverride)
			}
			if tc.files.globalOverride != "" {
				host.GlobalSettingsOverride = filepath.Join(outside, "global-override.json")
				writeFile(t, host.GlobalSettingsOverride, tc.files.globalOverride)
			}
			if tc.relativeGlobalOverride {
				host.GlobalSettingsOverride = "settings.json"
			}
			if tc.missingGlobalOverride {
				host.GlobalSettingsOverride = filepath.Join(outside, "missing.json")
			}
			for agentName, agentFiles := range tc.files.userAgents {
				for fileName, content := range agentFiles {
					writeFile(t, filepath.Join(host.UserAgentsDir(), agentName, fileName), content)
				}
			}

			homeBefore := snapshotTree(t, home)
			projectBefore := snapshotTree(t, projectDir)
			document, err := ResolveSettings(host, projectDir, tc.agent, tc.profile)
			if got := snapshotTree(t, home); !reflect.DeepEqual(got, homeBefore) {
				t.Errorf("home changed:\nbefore %v\nafter  %v", homeBefore, got)
			}
			if got := snapshotTree(t, projectDir); !reflect.DeepEqual(got, projectBefore) {
				t.Errorf("project changed:\nbefore %v\nafter  %v", projectBefore, got)
			}

			if tc.wantErrPart != "" || tc.wantErrAs != nil {
				if err == nil {
					t.Fatalf("expected an error, got document %v", document)
				}
				if tc.wantErrPart != "" && !strings.Contains(err.Error(), tc.wantErrPart) {
					t.Errorf("error = %v, want it to contain %q", err, tc.wantErrPart)
				}
				if tc.wantErrAs != nil && !errors.As(err, tc.wantErrAs) {
					t.Errorf("error = %T %v, want %T", err, err, tc.wantErrAs)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if document == nil {
				t.Fatal("document is nil; no settings must still be an empty object")
			}
			got, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("document =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// TestResolveSettingsCreatesNoHoleDir guards the "no side effects" promise on a home that has
// no ~/.hole at all, the state of a fresh install.
func TestResolveSettingsCreatesNoHoleDir(t *testing.T) {
	home := t.TempDir()
	if _, err := ResolveSettings(hostenv.Host{Home: home}, t.TempDir(), "claude", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".hole")); !os.IsNotExist(err) {
		t.Errorf("~/.hole was created (stat err = %v)", err)
	}
}

package sandbox

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lukashornych/hole/v2/assets"
	"github.com/lukashornych/hole/v2/internal/config"
)

const aptMirrorFile = "/etc/apt/hole-mirrors.txt"

// rewrittenURIs replaces a URIs field. By-Hash goes with it: apt 2.8 hangs on a by-hash index
// fetch through mirror+file when the first mirror is unreachable.
const rewrittenURIs = "URIs: mirror+file:" + aptMirrorFile + "\nBy-Hash: no"

// replaceURIs is what the script is expected to do to a deb822 file without continuation lines.
func replaceURIs(sources string) string {
	lines := strings.Split(sources, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "URIs:") {
			lines[i] = rewrittenURIs
		}
	}
	return strings.Join(lines, "\n")
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "apt-mirrors", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestAptMirrorsScript runs the embedded build step against copies of the ubuntu.sources files
// from ubuntu:24.04, with dpkg stubbed so both architectures run on any host.
func TestAptMirrorsScript(t *testing.T) {
	script, err := fs.ReadFile(assets.Agents(), "apt-mirrors.sh")
	if err != nil {
		t.Fatal(err)
	}
	amd64Sources := readFixture(t, "ubuntu-amd64.sources")
	arm64Sources := readFixture(t, "ubuntu-arm64.sources")
	const bothLists = "APT_MIRRORS_AMD64=http://cz.archive.ubuntu.com/ubuntu/ http://archive.ubuntu.com/ubuntu"

	tests := []struct {
		name    string
		arch    string
		env     []string
		sources *string // nil: no ubuntu.sources in the image
		// wantSources is the expected ubuntu.sources after the run; empty means unchanged.
		wantSources string
		wantMirrors string // empty: no mirror file may be written
		wantErr     string
	}{
		{
			name:    "no list leaves the sources alone",
			arch:    "amd64",
			sources: &amd64Sources,
		},
		{
			name:    "a list for the other architecture leaves the sources alone",
			arch:    "arm64",
			env:     []string{bothLists},
			sources: &arm64Sources,
		},
		{
			name:        "amd64",
			arch:        "amd64",
			env:         []string{bothLists, "APT_MIRRORS_ARM64=http://ports.example.com/ubuntu-ports/"},
			sources:     &amd64Sources,
			wantSources: replaceURIs(amd64Sources),
			wantMirrors: "http://cz.archive.ubuntu.com/ubuntu/\tpriority:1\nhttp://archive.ubuntu.com/ubuntu\tpriority:2\n",
		},
		{
			name:        "arm64",
			arch:        "arm64",
			env:         []string{bothLists, "APT_MIRRORS_ARM64=http://ports.example.com/ubuntu-ports/"},
			sources:     &arm64Sources,
			wantSources: replaceURIs(arm64Sources),
			wantMirrors: "http://ports.example.com/ubuntu-ports/\tpriority:1\n",
		},
		{
			name:    "unknown architecture leaves the sources alone",
			arch:    "riscv64",
			env:     []string{bothLists, "APT_MIRRORS_ARM64=http://ports.example.com/ubuntu-ports/"},
			sources: &amd64Sources,
		},
		{
			name:    "missing ubuntu.sources fails when a list is set",
			arch:    "amd64",
			env:     []string{bothLists},
			wantErr: "has no /etc/apt/sources.list.d/ubuntu.sources",
		},
		{
			name:    "missing ubuntu.sources is fine without a list",
			arch:    "amd64",
			sources: nil,
		},
		{
			name:        "field names are case-insensitive and continuation lines go with the field",
			arch:        "amd64",
			env:         []string{"APT_MIRRORS_AMD64=http://m/"},
			sources:     ptr("Types: deb\nuris: http://a/\n http://b/\nSuites: noble\n\nTypes: deb\nURIs: http://c/\nSuites: noble-security"),
			wantSources: "Types: deb\n" + rewrittenURIs + "\nSuites: noble\n\nTypes: deb\n" + rewrittenURIs + "\nSuites: noble-security\n",
			wantMirrors: "http://m/\tpriority:1\n",
		},
		{
			name:        "a comment inside a continued URIs field does not end it",
			arch:        "amd64",
			env:         []string{"APT_MIRRORS_AMD64=http://m/"},
			sources:     ptr("Types: deb\nURIs: http://a/\n# c\n\thttp://b/\nSuites: noble\n"),
			wantSources: "Types: deb\n" + rewrittenURIs + "\n# c\nSuites: noble\n",
			wantMirrors: "http://m/\tpriority:1\n",
		},
		{
			name:        "an existing By-Hash field is replaced, not duplicated",
			arch:        "amd64",
			env:         []string{"APT_MIRRORS_AMD64=http://m/"},
			sources:     ptr("Types: deb\nURIs: http://a/\nby-hash: force\nSuites: noble\n"),
			wantSources: "Types: deb\n" + rewrittenURIs + "\nSuites: noble\n",
			wantMirrors: "http://m/\tpriority:1\n",
		},
		{
			// set -f: an unquoted word with glob characters must reach apt as written.
			name:        "glob characters in a URL are not expanded",
			arch:        "amd64",
			env:         []string{"APT_MIRRORS_AMD64=http://m/* http://n/?"},
			sources:     ptr("URIs: http://a/\n"),
			wantSources: rewrittenURIs + "\n",
			wantMirrors: "http://m/*\tpriority:1\nhttp://n/?\tpriority:2\n",
		},
		{
			name:    "sources without a URIs field fail",
			arch:    "amd64",
			env:     []string{"APT_MIRRORS_AMD64=http://m/"},
			sources: ptr("Types: deb\nSuites: noble\n"),
			wantErr: "has no URIs field",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath := filepath.Join(dir, "apt-mirrors.sh")
			if err := os.WriteFile(scriptPath, script, 0o755); err != nil {
				t.Fatal(err)
			}
			stubDir := filepath.Join(dir, "bin")
			if err := os.MkdirAll(stubDir, 0o755); err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\necho " + test.arch + "\n"
			if err := os.WriteFile(filepath.Join(stubDir, "dpkg"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}

			root := filepath.Join(dir, "root")
			sourcesPath := filepath.Join(root, "etc", "apt", "sources.list.d", "ubuntu.sources")
			if err := os.MkdirAll(filepath.Dir(sourcesPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if test.sources != nil {
				// 0600, so the test proves the script leaves the file readable for _apt.
				if err := os.WriteFile(sourcesPath, []byte(*test.sources), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// A file the glob case would expand to, were set -f missing.
			globTarget := filepath.Join(dir, "http:", "m", "expanded")
			if err := os.MkdirAll(filepath.Dir(globTarget), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(globTarget, nil, 0o644); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command("bash", scriptPath)
			cmd.Dir = dir
			cmd.Env = append([]string{
				"PATH=" + stubDir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"APT_ROOT=" + root,
			}, test.env...)
			output, err := cmd.CombinedOutput()

			if test.wantErr != "" {
				if err == nil {
					t.Fatalf("script succeeded, want an error containing %q\n%s", test.wantErr, output)
				}
				if !strings.Contains(string(output), test.wantErr) {
					t.Errorf("output = %q, want it to contain %q", output, test.wantErr)
				}
			} else if err != nil {
				t.Fatalf("script failed: %v\n%s", err, output)
			}

			mirrorPath := filepath.Join(root, aptMirrorFile)
			mirrors, mirrorErr := os.ReadFile(mirrorPath)
			if test.wantMirrors == "" {
				if mirrorErr == nil {
					t.Errorf("a mirror file was written: %q", mirrors)
				}
			} else {
				if mirrorErr != nil {
					t.Fatalf("read mirror file: %v", mirrorErr)
				}
				if string(mirrors) != test.wantMirrors {
					t.Errorf("mirror file = %q, want %q", mirrors, test.wantMirrors)
				}
				assertMode(t, mirrorPath, 0o644)
			}

			if test.sources == nil {
				return
			}
			got, err := os.ReadFile(sourcesPath)
			if err != nil {
				t.Fatal(err)
			}
			want := test.wantSources
			if want == "" {
				want = *test.sources
			} else {
				assertMode(t, sourcesPath, 0o644)
			}
			if string(got) != want {
				t.Errorf("ubuntu.sources =\n%s\nwant\n%s", got, want)
			}
			if _, err := os.Stat(sourcesPath + ".hole-tmp"); err == nil {
				t.Error("the temporary file was left behind")
			}
		})
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", filepath.Base(path), got, want)
	}
}

func ptr(value string) *string { return &value }

// TestCanonicalConfigCarriesAptMirrors: without the mirrors in the canonical configuration a
// changed list would reuse a cached image built against the old one.
func TestCanonicalConfigCarriesAptMirrors(t *testing.T) {
	settings := &config.Settings{}
	settings.Container.AptMirrors.AMD64 = []string{"http://a/", "http://b/"}
	settings.Container.AptMirrors.ARM64 = []string{"http://p/"}

	got, err := canonicalConfig(settings, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.AptMirrorsAMD64, settings.Container.AptMirrors.AMD64) ||
		!reflect.DeepEqual(got.AptMirrorsARM64, settings.Container.AptMirrors.ARM64) {
		t.Errorf("canonical config mirrors = %v / %v", got.AptMirrorsAMD64, got.AptMirrorsARM64)
	}
}

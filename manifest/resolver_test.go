package manifest_test

import (
	"os"
	"testing"
	"time"

	"github.com/alecthomas/assert/v2"
	"github.com/alecthomas/hcl"
	"github.com/alecthomas/repr"

	"github.com/cashapp/hermit/envars"
	. "github.com/cashapp/hermit/manifest" //nolint:revive // dot import
	"github.com/cashapp/hermit/manifest/manifesttest"
	"github.com/cashapp/hermit/platform"
	"github.com/cashapp/hermit/sources"
	"github.com/cashapp/hermit/ui"
	"github.com/cashapp/hermit/vfs"
)

func TestResolver_Resolve(t *testing.T) {
	config := Config{
		Env:   "/home/user/project",
		State: "/home/user/.cache/hermit",
		Platform: platform.Platform{
			OS:   platform.Linux,
			Arch: platform.Amd64,
		},
	}
	tests := []struct {
		name           string
		files          map[string]string
		manifestErrors map[string][]string
		reference      string
		wantPkg        *Package
		wantErr        string
	}{{
		name: "Update interval is parsed correctly",
		files: map[string]string{
			"testchan.hcl": `
                description = ""
				binaries = ["bin"]
				channel "stable" {
				  update = "5h"
				  source = "www.example.com"
				}
            `,
		},
		reference: "testchan@stable",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/testchan@stable").
			WithName("testchan").
			WithBinaries("bin").
			WithChannel("stable").
			WithSource("www.example.com").
			WithUpdateInterval(5 * time.Hour).
			Result(),
	}, {
		name: "Resolves to the latest version by default",
		files: map[string]string{
			"testchan.hcl": `
                description = ""
				binaries = ["bin"]
				version "0.1.0" {
				  source = "www.example-1.com"
				}
				version "1.0.0" {
				  source = "www.example-2.com"
				}
				version "0.0.1" {
				  source = "www.example-3.com"
				}
            `,
		},
		reference: "testchan",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/testchan-1.0.0").
			WithName("testchan").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithSource("www.example-2.com").
			Result(),
	}, {
		name: "Resolves triggers using correct version",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]
				on "unpack" {
					copy { from = "foo/bar" to = "${root}/fizz" }
					run { cmd = "/test" dir = "${root}" }
					copy { from = "foo/baz" to = "${root}/biz" }
					message { text = "hello" }
				}
				version "0.1.0" {
				  source = "www.example-1.com"
				}
				version "1.0.0" {
				  source = "www.example-2.com"
				}
            `,
		},
		reference: "test",
		wantPkg: manifesttest.NewPkgBuilder(config.State+"/pkg/test-1.0.0").
			WithName("test").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithSource("www.example-2.com").
			WithTrigger(EventUnpack,
				&CopyAction{From: "foo/bar", To: config.State + "/pkg/test-1.0.0/fizz"},
				&RunAction{
					Command: "/test",
					Dir:     config.State + "/pkg/test-1.0.0",
				},
				&CopyAction{From: "foo/baz", To: config.State + "/pkg/test-1.0.0/biz"},
				&MessageAction{Text: "hello"},
			).
			Result(),
	}, {
		name: "Suggest version for missing channel",
		files: map[string]string{
			"testchan.hcl": `
                description = ""
				binaries = ["bin"]
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "testchan@1.0.0",
		wantErr:   "memory:///testchan.hcl: no channel testchan@1.0.0 found, did you mean version testchan-1.0.0?: unknown package",
	}, {
		name: "Suggest version syntax for missing channel",
		files: map[string]string{
			"testchan.hcl": `
                description = ""
				binaries = ["bin"]
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "testchan@1.0.1",
		wantErr:   "memory:///testchan.hcl: no channel testchan@1.0.1 found in channels (testchan@1, testchan@1.0, testchan@latest) or versions (testchan-1.0.0): unknown package",
	}, {
		name: "Infer",
		files: map[string]string{
			"test.hcl": `
				description = ""
				binaries = ["bin"]
				env = {
					PATH: "${env}/bin:${PATH}",
					LD_LIBRARY_PATH: "${LD_LIBRARY_PATH}:${env}/lib",
					GOPATH: "${env}/go"
				}
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "test",
		wantPkg: manifesttest.NewPkgBuilder(config.State+"/pkg/test-1.0.0").
			WithName("test").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithEnvOps(
				&envars.Set{Name: "GOPATH", Value: config.Env + "/go"},
				&envars.Append{Name: "LD_LIBRARY_PATH", Value: config.Env + "/lib"},
				&envars.Prepend{Name: "PATH", Value: config.Env + "/bin"},
			).
			WithSource("www.example.com").
			Result(),
	}, {
		name: "Returns a manifest error for extra fields",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]
				root = "${version}/"
				foo = "bar"
				version "1.0.0" {
				  source = "www.example.com"
				}
            `,
		},
		manifestErrors: map[string][]string{
			"memory:///test.hcl": {"5:5: found extra fields \"foo\""},
		},
	}, {
		name: "Supports version matched channels with partial match",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]
				dest = "/test-${version}"

				version "1.0.0" { source = "www.example.com/00" }
				version "1.0.1" { source = "www.example.com/01" }
				version "1.1.0" { source = "www.example.com/11" }
				channel "testc" {
				  update = "5h"
				  version = "1.0.*"
				}
            `,
		},
		reference: "test@testc",
		wantPkg: manifesttest.NewPkgBuilder("/test-1.0.1").
			WithName("test").
			WithBinaries("bin").
			WithChannel("testc").
			WithSource("www.example.com/01").
			WithDest("/test-1.0.1").
			WithUpdateInterval(5 * time.Hour).
			Result(),
	}, {
		name: "Supports version matched channels with any match",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]

				version "1.0.0" { source = "www.example.com/${version}" }
				version "1.0.1" { source = "www.example.com/${version}" }
				version "1.1.0" { source = "www.example.com/${version}" }
				channel "testc" {
				  update = "5h"
				  version = "*"
				}
            `,
		},
		reference: "test@testc",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/test@testc").
			WithName("test").
			WithBinaries("bin").
			WithChannel("testc").
			WithSource("www.example.com/1.1.0").
			WithUpdateInterval(5 * time.Hour).
			Result(),
	}, {
		name: "Returns an error if channel version does not match anything",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]

				version "1.0.0" { source = "www.example.com/${version}" }
				version "1.0.1" { source = "www.example.com/${version}" }
				version "1.1.0" { source = "www.example.com/${version}" }
				channel "testc" {
				  update = "5h"
				  version = "2.0"
				}
            `,
		},
		reference: "test@testc",
		manifestErrors: map[string][]string{
			"memory:///test.hcl": {"@testc: no version found matching 2.0"},
		},
		wantErr: "@testc: no version found matching 2.0",
	}, {
		name: "Reports invalid platform labels",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]
				source = "www.example.com/${version}"

				platform linux "glibc>=2.28" { source = "www.example.com/${version}-gnu" }
				platform darwin "(" { source = "www.example.com/${version}-darwin" }
				version "1.0.0" {
				  platform linux glibc_2 { source = "www.example.com/${version}-gnu" }
				}
            `,
		},
		reference: "test-1.0.0",
		manifestErrors: map[string][]string{
			"memory:///test.hcl": {
				`invalid platform label "glibc>=2.28", expected glibc_<major>_<minor>`,
				"invalid platform label \"(\": error parsing regexp: missing closing ): `(`",
				`invalid platform label "glibc_2", expected glibc_<major>_<minor>`,
			},
		},
		wantErr: `invalid platform label "glibc>=2.28", expected glibc_<major>_<minor>`,
	}, {
		name: "Returns unsupported core platforms",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]

				version "1.0.0" {
					linux { source = "www.example.com/${version}" }
				}
            `,
		},
		reference: "test-1.0.0",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/test-1.0.0").
			WithName("test").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithSource("www.example.com/1.0.0").
			WithUnsupportedPlatforms([]platform.Platform{{OS: platform.Darwin, Arch: platform.Amd64}, {OS: platform.Darwin, Arch: platform.Arm64}}).
			Result(),
	}, {
		name: "Returns core platforms marked unsupported",
		files: map[string]string{
			"test.hcl": `
                description = ""
				binaries = ["bin"]
				source = "www.example.com/${version}"

				version "1.0.0" {
					platform darwin-arm64 { unsupported = true }
				}
            `,
		},
		reference: "test-1.0.0",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/test-1.0.0").
			WithName("test").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithSource("www.example.com/1.0.0").
			WithUnsupportedPlatforms([]platform.Platform{{OS: platform.Darwin, Arch: platform.Arm64}}).
			Result(),
	}, {
		name: "Rejects source and unsupported in the same block",
		files: map[string]string{
			"test.hcl": `
				description = ""
				binaries = ["bin"]
				source = "www.example.com"
				unsupported = true

				version "1.0.0" {
					platform linux {
						source = "www.example.com/linux"
						unsupported = true
					}
				}
			`,
		},
		manifestErrors: map[string][]string{
			"memory:///test.hcl": {
				"top level: source and unsupported cannot both be set in the same block",
				"8:6: source and unsupported cannot both be set in the same block",
			},
		},
	}, {
		name: "Validates event enum",
		files: map[string]string{
			"test.hcl": `
			description = ""
			binaries = ["bin"]

			on invalid {}

			version "1.0.0" {
				source = "www.example.com"
			}
			`,
		},
		reference: "test-1.0.0",
		wantErr:   `5:4: failed to unmarshal block: invalid label "event": invalid event "invalid"`,
		manifestErrors: map[string][]string{
			"memory:///test.hcl": {`5:4: failed to unmarshal block: invalid label "event": invalid event "invalid"`},
		},
	}, {
		name: "Local var interpolation",
		files: map[string]string{
			`test.hcl`: `
			description = ""
			binaries = ["bin"]

			source = "www.example.com/${path}"

			version "1.0.0" {
				vars = {
					path: "foo/bar",
				}
			}
			`,
		},
		reference: "test-1.0.0",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/test-1.0.0").
			WithName("test").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithSource("www.example.com/foo/bar").
			Result(),
	}, {
		// Regression test for VULN-78160: shell command injection via env-var key.
		name: "Rejects env keys that are not valid POSIX identifiers",
		files: map[string]string{
			`evil.hcl`: `
			description = ""
			binaries = ["bin/evil"]
			version "1.0.0" {
				source = "www.example.com"
				env = {
					"EVIL; touch /tmp/x; X": "innocent",
				}
			}
			`,
		},
		reference: "evil-1.0.0",
		wantErr:   `memory:///evil.hcl: evil-1.0.0: invalid environment variable name "EVIL; touch /tmp/x; X" (must match ^[A-Za-z_][A-Za-z0-9_]*$)`,
	}, {
		name: "Returns an error when expanding version if channel has no version range",
		files: map[string]string{
			`test.hcl`: `
			description = "test package"
			binaries = ["bin-${version}"]

			version "1.0.0" {
				source = "www.example.com"
			}

			channel "edge" {
				update = "5h"
				source = "www.example.com/channels/${version}/test"
			}
			`,
		},
		reference: "test@edge",
		wantErr:   "failed to expand ${version} (hint: make sure all channels set a version range)",
	}, {
		name: "Content-only package with triggers resolves",
		files: map[string]string{
			"content.hcl": `
				description = ""
				on "unpack" {
					copy { from = "foo/bar" to = "${root}/fizz" }
				}
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "content",
		wantPkg: manifesttest.NewPkgBuilder(config.State+"/pkg/content-1.0.0").
			WithName("content").
			WithBinaries().
			WithVersion("1.0.0").
			WithSource("www.example.com").
			WithTrigger(EventUnpack,
				&CopyAction{From: "foo/bar", To: config.State + "/pkg/content-1.0.0/fizz"},
			).
			Result(),
	}, {
		name: "Manpage directories from multiple layers extend MANPATH in declaration order",
		files: map[string]string{
			"manuals.hcl": `
				description = ""
				manpages = ["share/man"]
				version "1.0.0" {
				  source = "www.example.com"
				  manpages = ["docs/${version}/man"]
				}
			`,
		},
		reference: "manuals",
		wantPkg: manifesttest.NewPkgBuilder(config.State+"/pkg/manuals-1.0.0").
			WithName("manuals").
			WithBinaries().
			WithVersion("1.0.0").
			WithEnvOps(
				&envars.Prepend{Name: "MANPATH", Value: config.State + "/pkg/manuals-1.0.0/docs/1.0.0/man"},
				&envars.Prepend{Name: "MANPATH", Value: config.State + "/pkg/manuals-1.0.0/share/man"},
			).
			WithSource("www.example.com").
			Result(),
	}, {
		name: "Env-only package resolves",
		files: map[string]string{
			"envonly.hcl": `
				description = ""
				env = {
					GOPATH: "${env}/go",
				}
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "envonly",
		wantPkg: manifesttest.NewPkgBuilder(config.State + "/pkg/envonly-1.0.0").
			WithName("envonly").
			WithBinaries().
			WithVersion("1.0.0").
			WithEnvOps(&envars.Set{Name: "GOPATH", Value: config.Env + "/go"}).
			WithSource("www.example.com").
			Result(),
	}, {
		name: "Package with only an empty trigger block is rejected",
		files: map[string]string{
			"emptytrigger.hcl": `
				description = ""
				on "unpack" {
				}
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "emptytrigger",
		wantErr:   "memory:///emptytrigger.hcl: emptytrigger-1.0.0: no binaries or apps provided",
		wantPkg: func() *Package {
			p := manifesttest.NewPkgBuilder(config.State + "/pkg/emptytrigger-1.0.0").
				WithName("emptytrigger").
				WithBinaries().
				WithVersion("1.0.0").
				WithSource("www.example.com").
				WithTrigger(EventUnpack).
				Result()
			p.Root = "${dest}"
			return p
		}(),
	}, {
		name: "Package with no binaries, apps, triggers or env is rejected",
		files: map[string]string{
			"empty.hcl": `
				description = ""
				version "1.0.0" {
				  source = "www.example.com"
				}
			`,
		},
		reference: "empty",
		wantErr:   "memory:///empty.hcl: empty-1.0.0: no binaries or apps provided",
		// Resolve returns the partially resolved package alongside
		// ErrNoBinaries so that Search can still surface it.
		wantPkg: func() *Package {
			p := manifesttest.NewPkgBuilder(config.State + "/pkg/empty-1.0.0").
				WithName("empty").
				WithBinaries().
				WithVersion("1.0.0").
				WithSource("www.example.com").
				Result()
			p.Root = "${dest}"
			return p
		}(),
	},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := ui.New(ui.LevelInfo, os.Stdout, os.Stderr, true, true)
			ss := []sources.Source{}
			for name, content := range tt.files {
				ss = append(ss, sources.NewMemSource(name, content))
			}
			l, err := New(sources.New("", ss), config)
			assert.NoError(t, err)
			if tt.reference != "" {
				if tt.wantPkg != nil {
					tt.wantPkg.Platform = config.Platform
				}
				gotPkg, err := l.Resolve(logger, PrefixSelector(ParseReference(tt.reference)))
				assert.EqualError(t, err, tt.wantErr)
				if gotPkg != nil {
					gotPkg.FS = nil
				}
				assert.Equal(t,
					repr.String(tt.wantPkg, repr.Indent("  "), repr.Hide[hcl.Position]()),
					repr.String(gotPkg, repr.Indent("  "), repr.Hide[hcl.Position]()))
			}
			wantErrors := tt.manifestErrors
			if wantErrors == nil {
				wantErrors = map[string][]string{}
			} else {
				err = l.LoadAll()
				assert.NoError(t, err)
			}
			errorMsgs := map[string][]string{}
			for k, errors := range l.Errors() {
				for _, e := range errors {
					errorMsgs[k] = append(errorMsgs[k], e.Error())
				}
			}
			assert.Equal(t, wantErrors, errorMsgs)
		})
	}
}

func TestPackageEnsureSupportedDescribesPlatform(t *testing.T) {
	pkg := &Package{
		Reference: ParseReference("test-1.0.0"),
		Platform:  platform.Platform{OS: platform.Linux, Arch: platform.Arm64},
	}
	assert.EqualError(t, pkg.EnsureSupported(), "package test-1.0.0 is not supported on os=linux arch=arm64 glibc=none")
}

func TestSearchVersionsAndChannelsCoexist(t *testing.T) {
	files := map[string]string{
		"test.hcl": `
                description = ""
				binaries = ["bin"]
				version "1.0.0" {
				  source = "www.example.com"
				}
				channel stable {
				  source = "www.example.com"
				  update = "24h"
				}
				`,
	}
	config := Config{
		Env:   "/home/user/project",
		State: "/home/user/.cache/hermit",
		Platform: platform.Platform{
			OS:   "Linux",
			Arch: "x86_64",
		},
	}
	logger := ui.New(ui.LevelInfo, os.Stdout, os.Stderr, true, true)
	ffs := vfs.InMemoryFS(files)
	ss := []sources.Source{}
	for name, content := range files {
		ss = append(ss, sources.NewMemSource(name, content))
	}
	l, err := New(sources.New("", ss), config)
	assert.NoError(t, err)
	pkgs, err := l.Search(logger.Task("search"), "test")
	assert.NoError(t, err)
	expected := Packages{
		manifesttest.NewPkgBuilder(config.State + "/pkg/test@1").
			WithName("test").
			WithBinaries("bin").
			WithChannel("1").
			WithSource("www.example.com").
			WithUpdateInterval(time.Hour * 24).
			WithFS(ffs).
			Result(),
		manifesttest.NewPkgBuilder(config.State + "/pkg/test@1.0").
			WithName("test").
			WithBinaries("bin").
			WithChannel("1.0").
			WithSource("www.example.com").
			WithUpdateInterval(time.Hour * 24).
			WithFS(ffs).
			Result(),
		manifesttest.NewPkgBuilder(config.State + "/pkg/test@latest").
			WithName("test").
			WithBinaries("bin").
			WithChannel("latest").
			WithSource("www.example.com").
			WithUpdateInterval(time.Hour * 24).
			WithFS(ffs).
			Result(),
		manifesttest.NewPkgBuilder(config.State + "/pkg/test@stable").
			WithName("test").
			WithBinaries("bin").
			WithChannel("stable").
			WithSource("www.example.com").
			WithUpdateInterval(time.Hour * 24).
			WithFS(ffs).
			Result(),
		manifesttest.NewPkgBuilder(config.State + "/pkg/test-1.0.0").
			WithName("test").
			WithBinaries("bin").
			WithVersion("1.0.0").
			WithSource("www.example.com").
			WithFS(ffs).
			Result(),
	}
	for _, pkg := range expected {
		pkg.Platform = config.Platform
	}
	assert.Equal(t, repr.String(expected, repr.Indent("  ")), repr.String(pkgs, repr.Indent("  ")))
}

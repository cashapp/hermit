package app

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/alecthomas/assert/v2"

	"github.com/cashapp/hermit"
	"github.com/cashapp/hermit/envars"
	"github.com/cashapp/hermit/hermittest"
	"github.com/cashapp/hermit/manifest"
)

func TestUninstallPackageMissingFromManifests(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "../archive/testdata/archive.tar.gz")
	})
	f := hermittest.NewEnvTestFixture(t, handler)
	f.WithManifests(map[string]string{
		"removed.hcl": `
			description = ""
			binaries = ["darwin_exe"]
			version "1.0.0" {
			  source = "` + f.Server.URL + `/archive.tar.gz"
			}
		`,
	})
	pkg, err := f.Env.Resolve(f.P, manifest.NameSelector("removed"), false)
	assert.NoError(t, err)
	_, err = f.Env.Install(f.P, pkg)
	assert.NoError(t, err)
	links := []string{
		filepath.Join(f.Env.BinDir(), ".removed-1.0.0.pkg"),
		filepath.Join(f.Env.BinDir(), "darwin_exe"),
	}
	for _, link := range links {
		_, err := os.Lstat(link)
		assert.NoError(t, err)
	}

	// Reopen the environment without the source that provided the manifest.
	info, err := hermit.LoadEnvInfo(f.Env.EnvDir())
	assert.NoError(t, err)
	env, err := hermit.OpenEnv(info, f.State, f.Cache.GetSource, envars.Envars{}, f.Server.Client(), nil)
	assert.NoError(t, err)

	cmd := &uninstallCmd{Packages: []manifest.GlobSelector{manifest.MustParseGlobSelector("removed")}}
	assert.NoError(t, cmd.Run(f.P, env))
	for _, link := range links {
		_, err := os.Lstat(link)
		assert.IsError(t, err, os.ErrNotExist)
	}

	// It is no longer installed, so a second attempt fails.
	assert.EqualError(t, cmd.Run(f.P, env), "package removed is not installed")
}

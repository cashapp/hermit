package hermit

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alecthomas/assert/v2"
)

// Sourcing the bootstrap must not publish BIN_DIR into the caller's shell.
// The copies under files/ are what hermit init installs into an environment.
func TestActivateScriptsKeepBINDIRLocal(t *testing.T) {
	t.Run("bash", func(t *testing.T) { checkPOSIXActivateKeepsBINDIR(t, "bash") })
	t.Run("zsh", func(t *testing.T) { checkPOSIXActivateKeepsBINDIR(t, "zsh") })
	t.Run("fish", func(t *testing.T) { checkFishActivateKeepsBINDIR(t) })
}

func TestActivateScriptSHA256Sums(t *testing.T) {
	db, err := files.ReadFile("files/script.sha256")
	assert.NoError(t, err)
	known := map[string]bool{}
	for _, line := range strings.Split(string(db), "\n") {
		line = strings.TrimSpace(line)
		if len(line) == 64 && !strings.HasPrefix(line, "#") {
			known[line] = true
		}
	}
	for _, name := range []string{"files/activate-hermit", "files/activate-hermit.fish"} {
		data, err := files.ReadFile(name)
		assert.NoError(t, err)
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		assert.True(t, known[got], "%s SHA256 %s is missing from files/script.sha256", name, got)
	}
}

func checkPOSIXActivateKeepsBINDIR(t *testing.T, shell string) {
	t.Helper()
	if _, err := exec.LookPath(shell); err != nil {
		if shell == "bash" {
			t.Fatal(err)
		}
		t.Skip(shell + " is not installed")
	}
	script, err := files.ReadFile("files/activate-hermit")
	assert.NoError(t, err)

	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	assert.NoError(t, os.MkdirAll(bin, 0o700))
	activate := filepath.Join(bin, "activate-hermit")
	assert.NoError(t, os.WriteFile(activate, script, 0o700))
	fake := fmt.Sprintf(`#!/bin/sh
case "$1" in
noop) exit 0 ;;
activate)
  printf 'export HERMIT_ENV=%%s\n' %q
  if [ -n "${HERMIT_FAKE_RETURN-}" ]; then
    printf 'return 0\n'
  fi
  exit 0
  ;;
env) printf '%%s\n' "$HERMIT_ENV" ;;
*) exit 1 ;;
esac
`, root)
	assert.NoError(t, os.WriteFile(filepath.Join(bin, "hermit"), []byte(fake), 0o700))

	probe := fmt.Sprintf(`
export BIN_DIR=caller-value
. %q >/dev/null
printf 'PRESERVED=%%s\n' "$BIN_DIR"
printf 'ENV=%%s\n' "${HERMIT_ENV-}"
if [ -n "${_hermit_bindir+x}" ]; then printf 'HELPER=yes\n'; else printf 'HELPER=no\n'; fi
if [ -n "${ZSH_VERSION-}" ]; then
  case $(typeset -p BIN_DIR) in
    export*) printf 'EXPORT=yes\n' ;;
    *) printf 'EXPORT=no\n' ;;
  esac
else
  case $(declare -p BIN_DIR) in
    "declare -x"*) printf 'EXPORT=yes\n' ;;
    *) printf 'EXPORT=no\n' ;;
  esac
fi
unset BIN_DIR
. %q >/dev/null
if [ -n "${BIN_DIR+x}" ]; then printf 'LEAK=yes\n'; else printf 'LEAK=no\n'; fi
if [ -n "${_hermit_bindir+x}" ]; then printf 'HELPER2=yes\n'; else printf 'HELPER2=no\n'; fi
export BIN_DIR=caller-value
export HERMIT_FAKE_RETURN=1
. %q >/dev/null
printf 'RETURN_PRESERVED=%%s\n' "$BIN_DIR"
if [ -n "${_hermit_bindir+x}" ]; then printf 'RETURN_HELPER=yes\n'; else printf 'RETURN_HELPER=no\n'; fi
printf 'RETURN_ENV=%%s\n' "${HERMIT_ENV-}"
`, activate, activate, activate)
	out := runActivateShell(t, shell, probe)
	got := parseActivateMarkers(out)
	want := map[string]string{
		"PRESERVED":        "caller-value",
		"ENV":              root,
		"EXPORT":           "yes",
		"HELPER":           "no",
		"LEAK":             "no",
		"HELPER2":          "no",
		"RETURN_PRESERVED": "caller-value",
		"RETURN_HELPER":    "no",
		"RETURN_ENV":       root,
	}
	for key, value := range want {
		assert.Equal(t, value, got[key], "%s %s\n%s", shell, key, out)
	}
	// The activation script is eval'd at top level. Wrapping it in a function
	// would make zsh exports local and would swallow a `return` from that script.
	body := string(script)
	assert.False(t, strings.Contains(body, "BIN_DIR="), "activate-hermit still assigns BIN_DIR")
	assert.True(t, strings.Contains(body, "unset _hermit_bindir\n"), "helper must be unset inside the eval, before a possible return")
	if shell != "bash" {
		return
	}

	cmd := exec.Command("bash", activate)
	cmd.Env = cleanActivateEnv()
	direct, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 33 {
		t.Fatalf("executing activate-hermit: %v\n%s", err, direct)
	}
	assert.True(t, strings.Contains(string(direct), "You must source this script"), "unexpected output\n%s", direct)
}

func checkFishActivateKeepsBINDIR(t *testing.T) {
	t.Helper()
	script, err := files.ReadFile("files/activate-hermit.fish")
	assert.NoError(t, err)
	body := string(script)
	fish, err := exec.LookPath("fish")
	if err != nil {
		// `if` is a fish block. `set -l` there shadows an existing BIN_DIR and
		// disappears with the block. A plain `set` updates the caller's variable.
		assert.True(t, strings.Contains(body, "set -l BIN_DIR "), "activate-hermit.fish must declare BIN_DIR with \"set -l\"")
		assert.False(t, strings.Contains(body, "\n    set BIN_DIR "), "activate-hermit.fish still assigns BIN_DIR without a scope")
		t.Log("fish is not installed; checked the local declaration only")
		return
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	assert.NoError(t, os.MkdirAll(bin, 0o700))
	activate := filepath.Join(bin, "activate-hermit.fish")
	assert.NoError(t, os.WriteFile(activate, script, 0o700))
	fake := fmt.Sprintf(`#!/bin/sh
case "$1" in
noop) exit 0 ;;
activate) printf 'set -gx HERMIT_ENV %%s\n' %q; exit 0 ;;
env) printf '%%s\n' "$HERMIT_ENV" ;;
*) exit 1 ;;
esac
`, root)
	assert.NoError(t, os.WriteFile(filepath.Join(bin, "hermit"), []byte(fake), 0o700))
	probe := fmt.Sprintf(`
set -gx BIN_DIR caller-value
source %q >/dev/null
echo PRESERVED=$BIN_DIR
echo ENV=$HERMIT_ENV
set -e BIN_DIR
source %q >/dev/null
if set -q BIN_DIR
  echo LEAK=yes
else
  echo LEAK=no
end
`, activate, activate)
	out := runActivateShell(t, fish, probe)
	got := parseActivateMarkers(out)
	assert.Equal(t, "caller-value", got["PRESERVED"], "fish\n%s", out)
	assert.Equal(t, root, got["ENV"], "fish\n%s", out)
	assert.Equal(t, "no", got["LEAK"], "fish\n%s", out)
	assert.True(t, strings.Contains(body, "set -l BIN_DIR "), "activate-hermit.fish must declare BIN_DIR with \"set -l\"")
	assert.False(t, strings.Contains(body, "\n    set BIN_DIR "), "activate-hermit.fish still assigns BIN_DIR without a scope")
}

func cleanActivateEnv() []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"TERM=dumb",
		"LANG=C",
	}
}

func runActivateShell(t *testing.T, shell string, probe string) string {
	t.Helper()
	args := []string{"-c", probe}
	switch filepath.Base(shell) {
	case "bash":
		args = []string{"--noprofile", "--norc", "-c", probe}
	case "zsh":
		args = []string{"--no-rcs", "-c", probe}
	case "fish":
		// -i: fish treats `status is-interactive` as false under `fish -c`
		// when standard input is not a terminal, and the bootstrap only
		// activates in an interactive shell.
		args = []string{"--no-config", "-i", "-c", probe}
	}
	cmd := exec.Command(shell, args...)
	cmd.Env = cleanActivateEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", shell, err, out)
	}
	return string(out)
}

func parseActivateMarkers(out string) map[string]string {
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "PRESERVED", "ENV", "EXPORT", "HELPER", "HELPER2", "LEAK",
			"RETURN_PRESERVED", "RETURN_HELPER", "RETURN_ENV":
			got[key] = value
		}
	}
	return got
}

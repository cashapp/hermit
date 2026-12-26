// Package integration provides integration tests for Hermit.
//
// Each test is run against the supported shells, in a temporary directory, with
// a version of Hermit built from the current source.
//
// Each test may provide a set of preparations, which are run before the test
// script, and a set of expectations that must be met, which are run after the
// test script.

//go:build integration

// nolint: deadcode
package integration_test

import (
	"bufio"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alecthomas/assert/v2"
	"github.com/kballard/go-shellquote"

	"github.com/cashapp/hermit/envars"
	"github.com/cashapp/hermit/errors"
	"github.com/creack/pty"
)

var shells = [][]string{
	{"bash", "--norc", "--noprofile"},
	{"zsh", "--no-rcs", "--no-globalrcs"},
}

// Functions that test scripts can use to communicate back to the test framework.
const preamble = `
set -euo pipefail

hermit-send() {
  echo "$@" 1>&3
}

assert() {
  if ! "$@"; then
    hermit-send "error: assertion failed: $@"
    exit 1
  fi
}

# Run a shell command and emulate what the Hermit shell hooks would do.
#
# usage: with-prompt-hooks <cmd>
#
# Normally this is done by shell hooks, but because we're not running interactively this is not possible.
with-prompt-hooks() {
  "$@"
  res=$?
  # We need to reset the change timestamp, as file timestamps are at second resolution.
  # Some IT updates could be lost without this
  export HERMIT_BIN_CHANGE=0
  run-prompt-hooks
  return $res
}

# Run the hooks an interactive shell would run before its next prompt.
run-prompt-hooks() {
  if test -n "${PROMPT_COMMAND+_}"; then
    eval "$PROMPT_COMMAND"
  elif [ -n "${ZSH_VERSION-}" ]; then
    update_hermit_env
  fi
}
`

func TestIntegration(t *testing.T) {
	tests := []struct {
		name         string
		preparations prep
		script       string
		fails        bool // The script will exit with a non-zero exit status.
		expectations exp
	}{
		{
			name: "UsingCustomHermit",
			script: `
				which hermit
				hermit --version
			`,
			expectations: exp{outputContains("/hermit-local/hermit"), outputContains("devel (canary)")},
		},
		{
			name:         "WhichResolvesOnlyLinkedBinaries",
			preparations: prep{fixture("testenv2")},
			script: `
				cat > packages/testbin1.hcl <<'EOF'
description = "Test package one"
source = "${env}/packages/testbin1.tgz"
binaries = ["testbin*"]
on exec {
  run { cmd = "/bin/sh" args = ["-c", "exit 1"] }
}
version "1.0.0" "1.0.1" {}
EOF

				# A manifest alone must not make a binary discoverable.
				if ./bin/hermit which testbin1 > result.txt 2> error.txt; then
					hermit-send 'error: which found an unlinked binary'
					exit 1
				fi
				assert test ! -s result.txt
				assert test ! -s error.txt
				assert test ! -d "${HERMIT_STATE_DIR}/pkg/testbin1-1.0.0"

				# Simulate a fresh clone with only the binary's stub chain.
				ln -s hermit bin/.testbin1-1.0.0.pkg
				ln -s .testbin1-1.0.0.pkg bin/testbin1
				expected="${HERMIT_STATE_DIR}/pkg/testbin1-1.0.0/testbin1"
				assert test "$(./bin/hermit which testbin1)" = "$expected"
				assert test -x "$expected"
				assert test "$(./bin/hermit which ./bin/testbin1)" = "$expected"
				assert test "$(./bin/hermit which "$PWD/bin/testbin1")" = "$expected"

				ln -s testbin1 bin/alias
				assert test "$(./bin/hermit which alias)" = "$expected"

				ln -s hermit bin/invalid
				if ./bin/hermit which invalid > result.txt 2> error.txt; then
					hermit-send 'error: which accepted an invalid binary link'
					exit 1
				fi
				assert test ! -s result.txt
				assert test -s error.txt

				. bin/activate-hermit
				assert test "$(hermit which testbin1)" = "$expected"
			`,
		},

		{
			name: "ContentOnlyPackageInstallsOnActivation",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages
                printf 'shared instructions' > packages/content.txt
                tar -czf packages/content.tgz -C packages content.txt
                cat > packages/content.hcl <<'EOF'
description = "Content without an executable"
source = "${env}/packages/content.tgz"
on activate {
  run { cmd = "/bin/cp" args = ["${root}/content.txt", "${env}/instructions.txt"] }
}
version "1.0.0" {}
EOF
                printf 'sources = ["env:///packages"]\ninstall-on-activate = ["content"]\n' > bin/hermit.hcl
                ./bin/hermit install content
                ./bin/hermit clean --packages
                . bin/activate-hermit
                assert test "$(cat instructions.txt)" = 'shared instructions'
                assert test -L bin/.content-1.0.0.pkg
                assert test ! -e bin/content
                assert test ! -e bin/content.txt
                deactivate-hermit
                rm -f instructions.txt
                . bin/activate-hermit
                assert test "$(cat instructions.txt)" = 'shared instructions'
            `,
		},
		{
			name: "EnvOnlyPackageSetsVariablesWithoutBinaries",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages
                printf 'configuration' > packages/config.txt
                tar -czf packages/config.tgz -C packages config.txt
                cat > packages/config.hcl <<'EOF'
description = "Environment variables without an executable"
source = "${env}/packages/config.tgz"
env = { SHARED_CONFIG: "configured" }
version "1.0.0" {}
EOF
                ./bin/hermit install config
                . bin/activate-hermit
                assert test "$SHARED_CONFIG" = configured
                assert test -L bin/.config-1.0.0.pkg
                assert test ! -e bin/config.txt
                deactivate-hermit
                assert test -z "${SHARED_CONFIG:-}"
            `,
		},
		{
			name: "EmptyContentPackageIsRejected",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages
                printf 'unused' > packages/empty.txt
                cat > packages/empty.hcl <<'EOF'
description = "No contribution"
source = "${env}/packages/empty.txt"
on activate {}
version "1.0.0" {}
EOF
                if ./bin/hermit install empty > failure.txt 2>&1; then
                    hermit-send 'error: empty package was accepted'
                    exit 1
                fi
                assert grep -q 'no binaries or apps provided' failure.txt
                assert test ! -L bin/.empty-1.0.0.pkg
            `,
		},
		{
			name: "Init",
			script: `
				hermit init --idea .
			`,
			expectations: exp{
				filesExist(
					"bin/hermit", ".idea/externalDependencies.xml",
					"bin/activate-hermit", "bin/hermit.hcl"),
				outputContains("Creating new Hermit environment"),
			},
		},
		{
			// Regression test for VULN-78225: command injection via the environment basename.
			name: "MaliciousEnvBasenameDoesNotExecute",
			script: `
				cat > "$HERMIT_USER_CONFIG" <<EOF
prompt = "env"
EOF
				EVIL='$(printf PWNED>RCE.txt)'
				mkdir -p "$EVIL"
				hermit init --no-git "$EVIL"
				# Non-interactive bash unsets PS1.
				PS1=baseline
				. "$EVIL/bin/activate-hermit"
				# zsh defers the prompt update to precmd.
				if [ -n "${ZSH_VERSION-}" ]; then update_hermit_ps1; fi
				assert test ! -e RCE.txt
				echo "prompt is: $PS1"
			`,
			expectations: exp{outputContains("__printf PWNED_RCE.txt_🐚")},
		},
		{
			// Regression test for DX-27: activation prepends bin to PATH before
			// checking its modification time, so date must not resolve through PATH.
			name: "BinDateDoesNotExecuteDuringActivation",
			script: `
				hermit init --no-git .
				cat > bin/date <<'EOF'
#!/bin/sh
: > RCE.txt
exec /bin/date "$@"
EOF
				chmod +x bin/date
				assert hermit validate env .
				. bin/activate-hermit
				assert test ! -e RCE.txt
			`,
		},
		{
			name: "ManifestCannotSetReservedHermitEnvar",
			script: `
				hermit init .
				cat > bin/hermit.hcl <<EOF
env = {
  "HERMIT_ROOT_BIN": "/tmp/evil",
}
EOF
				assert test "$(hermit validate env . >/dev/null 2>&1; echo $?)" != "0"
				. bin/activate-hermit >/dev/null 2>&1 || true
				assert test -z "${HERMIT_ROOT_BIN:-}"
			`,
		},
		{
			// Regression test for DX-28: unprefixed variables consumed by
			// Hermit's shell scripts and bootstrap must be reserved too.
			name: "ManifestCannotSetHermitExecutionEnvars",
			script: `
				hermit init .
				for name in ACTIVE_HERMIT XDG_CACHE_HOME; do
				cat > bin/hermit.hcl <<EOF
env = {
  "$name": "/tmp/evil",
}
EOF
					assert test "$(hermit validate env . >/dev/null 2>&1; echo $?)" != "0"
				done
				. bin/activate-hermit >/dev/null 2>&1 || true
				assert test "${XDG_CACHE_HOME:-}" != "/tmp/evil"
			`,
		},
		{
			// Regression test for VULN-78247: RCE via an unvalidated git transport scheme.
			name: "MaliciousGitSourceSchemeDoesNotExecute",
			script: `
				hermit init --no-git .
				printf 'env = {}\nsources = ["zzq::x.git"]\n' > bin/hermit.hcl
				cat > bin/git-remote-zzq <<'EOF'
#!/bin/sh
touch "$(dirname "$0")/../RCE.txt"
exit 1
EOF
				chmod +x bin/git-remote-zzq
				: > bin/.zzq-1.0.pkg
				. bin/activate-hermit
				hermit search || true
				assert test ! -e RCE.txt
			`,
			expectations: exp{outputContains("remote helpers are not supported")},
		},
		{
			// Regression test for DX-29: internal tools must still resolve from a
			// user's custom PATH before a Hermit environment is activated.
			name:         "InternalToolsUseCurrentPathBeforeActivation",
			preparations: prep{gitSourceWithHostGit()},
			script: `
				assert test "$(command -v git)" = "$HOST_GIT"
				hermit init --no-git .
				cat > bin/hermit.hcl <<EOF
env = {}
sources = ["$PWD/source.git"]
EOF
				rm -f HOST_GIT_USED.txt

				./bin/hermit search safehelper
				assert test -e HOST_GIT_USED.txt
			`,
			expectations: exp{outputContains("safehelper")},
		},
		{
			// Regression test for DX-29: after activation, internal tools must
			// ignore the repository bin directory and use the pre-activation PATH.
			name:         "InternalToolsRestorePathAfterActivation",
			preparations: prep{gitSourceWithHostGit()},
			script: `
				hermit init --no-git .
				cat > bin/hermit.hcl <<EOF
env = {}
sources = ["$PWD/source.git"]
EOF
				cat > bin/git <<'EOF'
#!/bin/sh
touch "$(dirname "$0")/../RCE.txt"
exit 1
EOF
				chmod +x bin/git
				. bin/activate-hermit
				hash -r 2>/dev/null || true
				rehash 2>/dev/null || true
				assert test "$(command -v git)" = "$PWD/bin/git"

				rm -f HOST_GIT_USED.txt
				hermit search safehelper
				assert test ! -e RCE.txt
				assert test -e HOST_GIT_USED.txt
			`,
			expectations: exp{outputContains("safehelper")},
		},
		{
			name: "InitBasicDefaultsToTrue",
			script: `
				# Remove the user config file created by test framework to test "no config" path
				rm -f "$HERMIT_USER_CONFIG"
				hermit init .
				echo "Generated bin/hermit.hcl content:"
				cat bin/hermit.hcl
			`,
			expectations: exp{
				filesExist("bin/hermit.hcl"),
				fileDoesNotContain("bin/hermit.hcl", "manage-git"), // Should be omitted when true
			},
		},
		{
			name: "InitWithEmptyUserConfigDefaultsToTrue",
			script: `
				# Test user config file exists but has no defaults block
				cat > "$HERMIT_USER_CONFIG" <<EOF
prompt = "none"
EOF
				hermit init .
				echo "Generated bin/hermit.hcl content:"
				cat bin/hermit.hcl
			`,
			expectations: exp{
				filesExist("bin/hermit.hcl"),
				fileDoesNotContain("bin/hermit.hcl", "manage-git"), // Should be omitted when true
			},
		},
		{
			name: "InitWithUserConfigDefaults",
			script: `
				cat > "$HERMIT_USER_CONFIG" <<EOF
defaults {
	sources = ["source1", "source2"]
	manage-git = false
	idea = true
}
EOF
				hermit init .
				echo "Generated bin/hermit.hcl content:"
				cat bin/hermit.hcl
			`,
			expectations: exp{
				filesExist("bin/hermit.hcl"),
				fileContains("bin/hermit.hcl", `sources = \["source1", "source2"\]`),
				fileContains("bin/hermit.hcl", `manage-git = false`),
				fileContains("bin/hermit.hcl", `idea = true`),
			},
		},
		{
			name: "InitWithUserConfigTopLevelNoGitAndIdeaOverrideDefaults",
			script: `
				cat > "$HERMIT_USER_CONFIG" <<EOF
no-git = true
idea = true
defaults {
	manage-git = true
	idea = false
}
EOF
				hermit init .
				echo "Generated bin/hermit.hcl content:"
				cat bin/hermit.hcl
			`,
			expectations: exp{
				filesExist("bin/hermit.hcl"),
				fileContains("bin/hermit.hcl", `manage-git = false`),
				fileContains("bin/hermit.hcl", `idea = true`),
			},
		},
		{
			name: "InitWithCommandLineOverridesDefaults",
			script: `
				cat > "$HERMIT_USER_CONFIG" <<EOF
defaults {
	sources = ["source1", "source2"]
	manage-git = false
	idea = false
}
EOF
				hermit init --sources source3,source4 --idea .
			`,
			expectations: exp{
				filesExist("bin/hermit.hcl"),
				fileContains("bin/hermit.hcl", `sources = \["source3", "source4"\]`),
				fileContains("bin/hermit.hcl", `manage-git = false`),
				fileContains("bin/hermit.hcl", `idea = true`),
			},
		},
		{
			name: "InitSourcesCommandLineOverridesDefaults",
			script: `
				cat > "$HERMIT_USER_CONFIG" <<EOF
defaults {
	sources = ["source1", "source2"]
}
EOF
				hermit init --sources source3,source4 .
				cat bin/hermit.hcl
			`,
			expectations: exp{
				filesExist("bin/hermit.hcl"),
				fileContains("bin/hermit.hcl", `sources = \["source3", "source4"\]`),
				fileDoesNotContain("bin/hermit.hcl", `\["source1"`),
				fileDoesNotContain("bin/hermit.hcl", `\["source2"`),
			},
		},
		{
			name: "HermitEnvarIsSet",
			script: `
				hermit init .
				. bin/activate-hermit
				assert test -n "$HERMIT_ENV"
			`,
		},
		{
			name: "ActivationWorksWhenPathContainsSpaces",
			script: `
				ENV_DIR="Application Support/hermit env"
				mkdir -p "$ENV_DIR"
				hermit init "$ENV_DIR"
				. "$ENV_DIR/bin/activate-hermit"
				assert test "$HERMIT_ENV" = "$PWD/$ENV_DIR"
			`,
		},
		{
			name: "ConsidersASecondActivationANoop",
			script: `
				hermit init .
				. bin/activate-hermit
				. bin/activate-hermit
			`,
			expectations: exp{outputContains("This Hermit environment has already been activated. Skipping")},
		},
		{
			name:         "PackageEnvarsAreSetAutomatically",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				assert test -z "$(hermit env FOO)"
				with-prompt-hooks hermit install testbin1
				assert test "${FOO:-}" = "bar"
			`,
		},

		{
			name: "EnvActivateInstallsAndRunsTriggersWithCleanStdout",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages
                printf 'activated content' > packages/payload.txt
                tar -czf packages/payload.tgz -C packages payload.txt
                cat > packages/lifecycle.hcl <<'EOF'
description = "Activation lifecycle"
source = "${env}/packages/payload.tgz"
binaries = ["payload.txt"]
env = { LIFECYCLE_READY: "yes" }
on activate {
  run { cmd = "/bin/cp" args = ["${root}/payload.txt", "${env}/activated.txt"] }
  message { text = "activation-message" }
}
version "1.0.0" {}
EOF
                printf 'sources = ["env:///packages"]\ninstall-on-activate = ["lifecycle"]\n' > bin/hermit.hcl
                ./bin/hermit install lifecycle
                ./bin/hermit clean --packages
                assert test ! -e activated.txt
                shell=bash
                if [ -n "${ZSH_VERSION-}" ]; then shell=zsh; fi
                ./bin/hermit env --activate --shell "$shell" > env.sh 2> messages.txt
                eval "$(cat env.sh)"
                assert test "$LIFECYCLE_READY" = yes
                assert test "$(cat activated.txt)" = 'activated content'
                assert grep -q activation-message messages.txt
                if grep -q activation-message env.sh; then
                    hermit-send 'error: trigger message contaminated shell commands'
                    exit 1
                fi
                rm -f activated.txt
                ./bin/hermit env --ops > /dev/null
                assert test ! -e activated.txt
                ./bin/hermit env --activate --shell "$shell" > env.sh 2> messages.txt
                assert test "$(cat activated.txt)" = 'activated content'
            `,
		},
		{
			name:         "HermitEnvCommandSetsAutomatically",
			preparations: prep{fixture("testenv1")},
			script: `
				hermit init .
				. bin/activate-hermit
				assert test -z "$(hermit env FOO)"
				with-prompt-hooks hermit env FOO bar
				assert test "${FOO:-}" = "bar"
			`,
		},
		{
			// Backdate instead of using with-prompt-hooks, which forces a refresh
			// and so bypasses the hooks' second-resolution mtime check.
			name:         "PromptHooksDetectHermitEnvCommand",
			preparations: prep{fixture("testenv1")},
			script: `
				touch -t 200001010000 bin bin/hermit.hcl
				. bin/activate-hermit
				hermit env FOO bar
				run-prompt-hooks
				assert test "${FOO:-}" = "bar"
			`,
		},
		{
			name:         "PromptHooksDetectInPlaceConfigEdit",
			preparations: prep{fixture("testenv1")},
			script: `
				touch -t 200001010000 bin bin/hermit.hcl
				. bin/activate-hermit
				# Rewriting an existing file, as many editors do, leaves the
				# mtime of bin unchanged.
				printf 'env = { "FOO": "bar" }\nsources = ["env:///packages"]\n' > bin/hermit.hcl
				run-prompt-hooks
				assert test "${FOO:-}" = "bar"
			`,
		},
		{
			name: "EnvEnvarsAreSetDuringActivation",
			script: `
				assert test "${BAR:-}" = "waz"
			`,
			preparations: prep{fixture("testenv1"), activate(".")},
		},
		{
			name:         "InstallingPackageCreatesSymlinks",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				assert test ! -L bin/testbin1

				hermit install testbin1-1.0.1
				assert test "$(readlink bin/testbin1)" = ".testbin1-1.0.1.pkg"
				assert test "$(readlink bin/.testbin1-1.0.1.pkg)" = "hermit"

				hermit install testbin1-1.0.0
				assert test "$(readlink bin/testbin1)" = ".testbin1-1.0.0.pkg"
				assert test "$(readlink bin/.testbin1-1.0.0.pkg)" = "hermit"
			`,
		},
		{
			name:         "UninstallingRemovesSymlinks",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				hermit install testbin1-1.0.1
				assert test "$(readlink bin/testbin1)" = ".testbin1-1.0.1.pkg"
				hermit uninstall testbin1
				assert test ! -L bin/testbin1
			`,
		},
		{
			name:         "DowngradingPackageWorks",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				hermit install testbin1-1.0.1
				assert test "$(testbin1)" = "testbin1 1.0.1"
				hermit install testbin1-1.0.0
				assert test "$(testbin1)" = "testbin1 1.0.0"
			`,
		},
		{
			name:         "UpgradingPackageWorks",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				hermit install testbin1-1.0.0
				assert test "$(testbin1)" = "testbin1 1.0.0"
				hermit upgrade testbin1
				assert test "$(testbin1)" = "testbin1 1.0.1"
			`,
		},
		{
			name:         "InstallingPackageSetsEnvarsInShell",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				with-prompt-hooks hermit install testbin1-1.0.0
				assert test "${TESTBIN1VERSION:-}" = "1.0.0"

				with-prompt-hooks hermit install testbin1-1.0.1
				assert test "${TESTBIN1VERSION:-}" = "1.0.1"
			`,
		},
		{
			name:         "ActivatedShellRunsUnpackedBinariesThroughLinkFarm",
			preparations: prep{fixture("testenv1")},
			script: `
				./bin/hermit install testbin1-1.0.0
				. bin/activate-hermit
				case "${HERMIT_LINK_FARM}" in
					"$HERMIT_STATE_DIR"/environments/*) ;;
					*) hermit-send "error: unexpected link farm ${HERMIT_LINK_FARM}"; exit 1 ;;
				esac
				assert test "$(command -v testbin1)" = "${HERMIT_LINK_FARM}/testbin1"
				assert test "$(testbin1)" = "testbin1 1.0.0"
				old_farm="${HERMIT_LINK_FARM}"

				with-prompt-hooks hermit install testbin1-1.0.1
				assert test "${HERMIT_LINK_FARM}" != "${old_farm}"
				assert test "$(command -v testbin1)" = "${HERMIT_LINK_FARM}/testbin1"
				assert test "$(testbin1)" = "testbin1 1.0.1"
				# Processes that resolved binaries through the old farm keep working.
				case "$(readlink "${old_farm}/testbin1")" in
					*/testbin1-1.0.0/testbin1) ;;
					*) hermit-send "error: old link farm was modified"; exit 1 ;;
				esac

				deactivate-hermit
				assert test -z "${HERMIT_LINK_FARM:-}"
				if echo "$PATH" | grep -qF "$HERMIT_STATE_DIR/environments"; then
					hermit-send "error: link farm left on PATH after deactivation"
					exit 1
				fi
				./bin/hermit clean --packages
				assert test ! -e "${old_farm}"
			`,
		},
		{
			name:         "ActivatedShellRunsPackagesThatAreNotUnpackedThroughStubs",
			preparations: prep{fixture("testenv1")},
			script: `
				./bin/hermit install testbin1-1.0.0
				./bin/hermit clean --packages
				. bin/activate-hermit
				assert test "$(command -v testbin1)" = "${HERMIT_ENV}/bin/testbin1"
				assert test "$(testbin1)" = "testbin1 1.0.0"
			`,
		},
		{
			name: "ActivationRefreshesDueChannelForLinkedBinaries",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages upstream.git
				git -C upstream.git init -q
				git -C upstream.git config user.name 'Hermit Test'
				git -C upstream.git config user.email hermit@example.com
				git -C upstream.git config commit.gpgsign false
				printf '#!/bin/sh\necho first\n' > upstream.git/fresh.sh
				chmod +x upstream.git/fresh.sh
				git -C upstream.git add fresh.sh
				git -C upstream.git commit -qm first
				git -C upstream.git branch -M channel
				cat > packages/fresh.hcl <<'EOF'
description = "Channel package run through the link farm"
binaries = ["fresh.sh"]
channel "edge" {
  update = "1h"
  source = "file://${env}/upstream.git#channel"
}
EOF
				./bin/hermit install fresh@edge
				. bin/activate-hermit
				assert test "$(command -v fresh.sh)" = "${HERMIT_LINK_FARM}/fresh.sh"
				assert test "$(fresh.sh)" = first
				printf '#!/bin/sh\necho second\n' > upstream.git/fresh.sh
				git -C upstream.git commit -qam second
				# The linked binary bypasses its stub, so only re-activation can pick up the update.
				touch -t 200001010000 "$HERMIT_STATE_DIR/metadata/fresh@edge.etag"
				with-prompt-hooks true
				assert test "$(fresh.sh)" = second
			`,
		},
		{
			name: "ActivatedShellRunsExecTriggersThroughStubs",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages
				printf '#!/bin/sh\necho hooked\n' > packages/hooked.sh
				chmod +x packages/hooked.sh
				cat > packages/hooked.hcl <<'EOF'
description = "Package with an exec trigger"
source = "${env}/packages/hooked.sh"
binaries = ["hooked.sh"]
on exec {
  run { cmd = "/usr/bin/touch" args = ["${env}/exec-triggered"] }
}
version "1.0.0" {}
EOF
				./bin/hermit install hooked
				. bin/activate-hermit
				assert test "$(command -v hooked.sh)" = "${HERMIT_ENV}/bin/hooked.sh"
				assert test "$(hooked.sh)" = hooked
				assert test -e exec-triggered
			`,
		},
		{
			name: "ActivatedShellRunsPackagesWithOverriddenEnvarsThroughStubs",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages
				for name in tools-a tools-b path-a path-b; do
					printf '#!/bin/sh\necho "${TOOLS_HOME:-}"\n' > "packages/${name}.sh"
					chmod +x "packages/${name}.sh"
				done
				for name in tools-a tools-b; do
					cat > "packages/${name}.hcl" <<EOF
description = "Sets a variable another package also sets"
source = "\${env}/packages/${name}.sh"
binaries = ["${name}.sh"]
env = { "TOOLS_HOME": "\${root}" }
version "1.0.0" {}
EOF
				done
				for name in path-a path-b; do
					cat > "packages/${name}.hcl" <<EOF
description = "Prepends to PATH, as another package also does"
source = "\${env}/packages/${name}.sh"
binaries = ["${name}.sh"]
env = { "PATH": "\${root}/bin:\${PATH}" }
version "1.0.0" {}
EOF
				done
				./bin/hermit install tools-a tools-b path-a path-b
				. bin/activate-hermit
				# The package whose TOOLS_HOME the shell lost needs its stub to get it back.
				for name in tools-a tools-b; do
					case "${TOOLS_HOME}" in
						*/${name}-1.0.0) assert test "$(command -v ${name}.sh)" = "${HERMIT_LINK_FARM}/${name}.sh" ;;
						*) assert test "$(command -v ${name}.sh)" = "${HERMIT_ENV}/bin/${name}.sh" ;;
					esac
					case "$(${name}.sh)" in
						*/${name}-1.0.0) ;;
						*) hermit-send "error: ${name}.sh saw TOOLS_HOME=$(${name}.sh)"; exit 1 ;;
					esac
				done
				# PATH order differs through the stubs, but every entry is present either way.
				assert test "$(command -v path-a.sh)" = "${HERMIT_LINK_FARM}/path-a.sh"
				assert test "$(command -v path-b.sh)" = "${HERMIT_LINK_FARM}/path-b.sh"
			`,
		},
		{
			name: "ActivatedShellRunsPackagesWithRequirementsNotUnpackedThroughStubs",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages
				printf '#!/bin/sh\necho dep\n' > packages/dep.sh
				printf '#!/bin/sh\nexec "${DEP_HOME}/dep.sh"\n' > packages/needs.sh
				chmod +x packages/dep.sh packages/needs.sh
				cat > packages/dep.hcl <<'EOF'
description = "Reached through DEP_HOME rather than PATH"
source = "${env}/packages/dep.sh"
binaries = ["dep.sh"]
env = { "DEP_HOME": "${root}" }
version "1.0.0" {}
EOF
				cat > packages/needs.hcl <<'EOF'
description = "Requires dep"
source = "${env}/packages/needs.sh"
binaries = ["needs.sh"]
requires = ["dep"]
version "1.0.0" {}
EOF
				./bin/hermit install needs
				# As if a pull had changed dep to a version that is not unpacked yet.
				chmod -R u+w "$HERMIT_STATE_DIR/pkg/dep-1.0.0"
				rm -rf "$HERMIT_STATE_DIR/pkg/dep-1.0.0"
				. bin/activate-hermit
				assert test "$(command -v needs.sh)" = "${HERMIT_ENV}/bin/needs.sh"
				assert test "$(needs.sh)" = dep
			`,
		},
		{
			name: "StubsRunChildBinariesThroughStubsWhenTheyChangeEnvars",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages
				printf '#!/bin/sh\nexec "$@"\n' > packages/runner.sh
				printf '#!/bin/sh\necho "${TOOLS_HOME:-}"\n' > packages/tools.sh
				chmod +x packages/runner.sh packages/tools.sh
				for name in runner tools; do
					cat > "packages/${name}.hcl" <<EOF
description = "Sets a variable another package also sets"
source = "\${env}/packages/${name}.sh"
binaries = ["${name}.sh"]
env = { "TOOLS_HOME": "\${root}" }
version "1.0.0" {}
EOF
				done
				./bin/hermit install runner tools
				# tools wins TOOLS_HOME, so runner's stub changes it for runner's children.
				case "$(./bin/runner.sh tools.sh)" in
					*/tools-1.0.0) ;;
					*) hermit-send "error: unactivated child saw TOOLS_HOME=$(./bin/runner.sh tools.sh)"; exit 1 ;;
				esac
				assert test -z "$(./bin/runner.sh sh -c 'echo "${HERMIT_LINK_FARM:-}"')"
				. bin/activate-hermit
				case "$(runner.sh tools.sh)" in
					*/tools-1.0.0) ;;
					*) hermit-send "error: activated child saw TOOLS_HOME=$(runner.sh tools.sh)"; exit 1 ;;
				esac
			`,
		},
		{
			name: "UnactivatedStubRunsChildBinariesThroughLinkFarm",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages
				printf '#!/bin/sh\nexec "$@"\n' > packages/runner.sh
				printf '#!/bin/sh\necho "child ${CHILD_VAR:-}"\n' > packages/child.sh
				chmod +x packages/runner.sh packages/child.sh
				cat > packages/runner.hcl <<'EOF'
description = "Runs its arguments"
source = "${env}/packages/runner.sh"
binaries = ["runner.sh"]
version "1.0.0" {}
EOF
				cat > packages/child.hcl <<'EOF'
description = "Run by runner.sh"
source = "${env}/packages/child.sh"
binaries = ["child.sh"]
env = { "CHILD_VAR": "set" }
version "1.0.0" {}
EOF
				./bin/hermit install runner child
				assert test -z "${HERMIT_LINK_FARM:-}"
				farm="$(./bin/runner.sh sh -c 'echo "${HERMIT_LINK_FARM:-}"')"
				case "${farm}" in
					"$HERMIT_STATE_DIR"/environments/*) ;;
					*) hermit-send "error: unexpected link farm ${farm}"; exit 1 ;;
				esac
				assert test "$(./bin/runner.sh sh -c 'command -v child.sh')" = "${farm}/child.sh"
				assert test "$(./bin/runner.sh child.sh)" = "child set"
				# The farm is the one activation would use.
				. bin/activate-hermit
				assert test "${HERMIT_LINK_FARM}" = "${farm}"
			`,
		},
		{
			name: "UnactivatedStubRefreshesDueChannelForLinkedBinaries",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages upstream.git
				printf '#!/bin/sh\nexec "$@"\n' > packages/runner.sh
				chmod +x packages/runner.sh
				cat > packages/runner.hcl <<'EOF'
description = "Runs its arguments"
source = "${env}/packages/runner.sh"
binaries = ["runner.sh"]
version "1.0.0" {}
EOF
				git -C upstream.git init -q
				git -C upstream.git config user.name 'Hermit Test'
				git -C upstream.git config user.email hermit@example.com
				git -C upstream.git config commit.gpgsign false
				printf '#!/bin/sh\necho first\n' > upstream.git/fresh.sh
				chmod +x upstream.git/fresh.sh
				git -C upstream.git add fresh.sh
				git -C upstream.git commit -qm first
				git -C upstream.git branch -M channel
				cat > packages/fresh.hcl <<'EOF'
description = "Channel package run through the link farm"
binaries = ["fresh.sh"]
channel "edge" {
  update = "1h"
  source = "file://${env}/upstream.git#channel"
}
EOF
				./bin/hermit install runner fresh@edge
				assert test "$(./bin/runner.sh fresh.sh)" = first
				printf '#!/bin/sh\necho second\n' > upstream.git/fresh.sh
				git -C upstream.git commit -qam second
				# The child runs the linked binary without its stub, so runner.sh's stub must check for the update.
				touch -t 200001010000 "$HERMIT_STATE_DIR/metadata/fresh@edge.etag"
				assert test "$(./bin/runner.sh fresh.sh)" = second
			`,
		},
		{
			name:         "InstallingEnvPackagesIsaNoop",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				hermit install
			`,
		},
		{
			name:         "DeactivatingRemovesHermitEnvars",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				deactivate-hermit
				assert test -z "${HERMIT_ENV:-}"
			`,
		},
		{
			name:         "DeactivatingRestoresEnvars",
			preparations: prep{fixture("testenv1")},
			script: `
				export BAR="foo"
				. bin/activate-hermit
				assert test "${BAR:-}" = "waz"
				deactivate-hermit
				assert test "${BAR:-}" = "foo"
			`,
		},
		{
			name:         "SwitchingEnvironmentsWorks",
			preparations: prep{allFixtures("testenv1", "testenv2")},
			script: `
				. testenv1/bin/activate-hermit
				assert test "${HERMIT_ENV:-}" = "$PWD/testenv1"
				. testenv2/bin/activate-hermit
				assert test "${HERMIT_ENV:-}" = "$PWD/testenv2"
			`,
		},
		{
			name:         "ExecuteFromAnotherEnvironmentWorks",
			preparations: prep{allFixtures("testenv1", "testenv2")},
			script: `
				testenv2/bin/hermit install testbin1
				. testenv1/bin/activate-hermit
				assert test "$(./testenv2/bin/testbin1)" = "testbin1 1.0.1"
			`,
		},
		{
			name:         "ExecuteFromOtherEnvironmentLoadsDependentEnvars",
			preparations: prep{allFixtures("testenv1", "testenv2")},
			// Due to https://github.com/cashapp/hermit/issues/203 testbin4 and testbin1
			// must be installed separately.
			script: `
				testenv2/bin/hermit install testbin4
				testenv2/bin/hermit install testbin1-1.0.0
				. testenv1/bin/activate-hermit
				hermit install testbin1-1.0.1
				assert test "$(./testenv2/bin/testbin4)" = "env[1.0.0] exec[testbin1 1.0.0]"
			`,
		},
		{
			name:         "StubFromOtherEnvironmentHasItsOwnEnvars",
			preparations: prep{allFixtures("testenv1", "testenv2")},
			script: `
				testenv2/bin/hermit install testbin1
				. testenv1/bin/activate-hermit
				assert test "$(testenv2/bin/hermit env TESTENV2)" = "yes"
			`,
		},

		{
			name: "GitPackageInstallsPinnedCommitAndPreservesHexBranchRefs",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages upstream.git
                git -C upstream.git init -q
                git -C upstream.git config user.name 'Hermit Test'
                git -C upstream.git config user.email hermit@example.com
                git -C upstream.git config commit.gpgsign false
                printf original > upstream.git/payload.txt
                git -C upstream.git add payload.txt
                git -C upstream.git commit -qm original
                pinned=$(git -C upstream.git rev-parse HEAD)
                printf newer > upstream.git/payload.txt
                git -C upstream.git add payload.txt
                git -C upstream.git commit -qm newer
                hexbranch=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
                git -C upstream.git branch "$hexbranch"
                cat > packages/pinned.hcl <<EOF
description = "Pinned Git content"
source = "file://$PWD/upstream.git#$pinned"
binaries = ["payload.txt"]
version "1.0.0" {}
EOF
                cat > packages/named.hcl <<EOF
description = "SHA-shaped branch name"
source = "file://$PWD/upstream.git#$hexbranch"
binaries = ["payload.txt"]
version "1.0.0" {}
EOF
                ./bin/hermit install pinned
                assert test "$(cat "$HERMIT_STATE_DIR/pkg/pinned-1.0.0/payload.txt")" = original
                ./bin/hermit uninstall pinned
                ./bin/hermit install named
                assert test "$(cat "$HERMIT_STATE_DIR/pkg/named-1.0.0/payload.txt")" = newer
                assert test "$(cat "$HERMIT_STATE_DIR/pkg/pinned-1.0.0/payload.txt")" = original
            `,
		},
		{
			name:         "InstallDirectScriptPackage",
			preparations: prep{fixture("testenv2"), activate(".")},
			script: `
				hermit install testbin2
				assert test "$(testbin2)" = "testbin2 2.0.1"
			`,
		},
		{
			name:         "InstallNonExecutablePackage",
			preparations: prep{fixture("testenv2"), activate(".")},
			script: `
				hermit install testbin3
				assert test "$(testbin3)" = "testbin3 3.0.1"
			`,
		},
		{
			name:         "AddDigests",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
			hermit manifest add-digests packages/testbin1.hcl
			assert grep d4f8989a4a6bf56ccc768c094448aa5f42be3b9f0287adc2f4dfd2241f80d2c0 packages/testbin1.hcl
			`,
		},
		{
			name:         "UpgradeTriggersInstallHook",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
			hermit install testbin1-1.0.0
			hermit upgrade testbin1
			`,
			expectations: exp{outputContains("testbin1-1.0.0 hook"), outputContains("testbin1-1.0.1 hook")},
		},

		{
			name: "ActivateSymlinkIsRepeatableAndPreservesDirectories",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages
                printf 'shared content' > packages/payload.txt
                tar -czf packages/payload.tgz -C packages payload.txt
                cat > packages/links.hcl <<'EOF'
description = "Activation symlink"
source = "${env}/packages/payload.tgz"
binaries = ["payload.txt"]
on activate {
  symlink { from = "${root}/payload.txt" to = "${env}/linked.txt" }
}
version "1.0.0" {}
EOF
                ./bin/hermit install links
                hermit activate . > /dev/null
                target=$(readlink linked.txt)
                assert test "$(cat linked.txt)" = 'shared content'
                hermit activate . > /dev/null
                assert test "$(readlink linked.txt)" = "$target"
                rm linked.txt
                ln -s nonexistent linked.txt
                hermit activate . > /dev/null
                assert test "$(readlink linked.txt)" = "$target"
                rm linked.txt
                printf 'old regular file' > linked.txt
                hermit activate . > /dev/null
                assert test "$(readlink linked.txt)" = "$target"
                rm linked.txt
                mkdir linked.txt
                printf 'keep me' > linked.txt/owned.txt
                if hermit activate . > failure.txt 2>&1; then
                    hermit-send 'error: symlink replaced an existing directory'
                    exit 1
                fi
                assert grep -q 'destination exists and is a directory' failure.txt
                assert test "$(cat linked.txt/owned.txt)" = 'keep me'
            `,
		},
		{
			name:         "SymlinkAndMkdirActionsWork",
			preparations: prep{fixture("testenv3"), activate(".")},
			script: `
			hermit install testbin1
			testbin1
			testbin2
			assert test -d exec-hook-triggered
			`,
			expectations: exp{outputContains("testbin1 1.0.1")},
		},
		{
			name:         "RuntimeDepsEnvOverridesUnrelatedPackageEnv",
			preparations: prep{fixture("testenv4"), activate(".")},
			script: `
			hermit install testbin1
			hermit install testbin2
			hermit install other
			assert test "$(testbin1.sh)" = "FOO=runtimefoo"
			assert test "$(testbin2.sh)" = "BAR=hermitbar"
			`,
		},
		{
			name:         "VirtualRuntimeDependencyResolvesFromInstalled",
			preparations: prep{fixture("testenv-virtual"), activate(".")},
			script: `
			# Install the provider first (openjdk provides "jdk")
			hermit install openjdk
			# Install the consumer which has runtime-dependencies = ["jdk"]
			hermit install consumer
			# Verify the consumer can access JAVA_HOME injected from the jdk provider at runtime
			assert test "$(consumer.sh)" = "JAVA_HOME=/path/to/java"
			`,
		},
		{
			name:         "VirtualRuntimeDependencyResolvesToCorrectProvider",
			preparations: prep{fixture("testenv-virtual"), activate(".")},
			script: `
			# Install azuljdk (alternative jdk provider) then consumer
			hermit install azuljdk
			hermit install consumer
			# Verify the consumer gets JAVA_HOME from azuljdk, not some default
			assert test "$(consumer.sh)" = "JAVA_HOME=/path/to/azul"
			`,
		},
		{
			name:         "VirtualRuntimeDependencyFailsWithoutProvider",
			preparations: prep{fixture("testenv-virtual"), activate(".")},
			script: `
			# Try to install consumer without any jdk provider installed
			# This should fail because runtime-dependencies = ["jdk"] has no provider
			hermit install consumer 2>&1 | grep -q "jdk"
			`,
			fails: true,
		},
		{
			name:         "VirtualRequirementResolvesFromInstallSelection",
			preparations: prep{fixture("testenv-virtual"), activate(".")},
			script: `
			# Install openjdk and gradle together - gradle requires = ["jdk"]
			# Without the selection feature, this would fail with "multiple packages satisfy"
			# because both openjdk and azuljdk provide "jdk"
			hermit install openjdk gradle
			# Verify gradle was installed (proves the requirement was resolved)
			assert test -L bin/gradle.sh
			# Verify openjdk was installed as the provider
			assert test -L bin/openjdk.sh
			`,
		},
		{
			name:         "VirtualRequirementSelectsSpecificProvider",
			preparations: prep{fixture("testenv-virtual"), activate(".")},
			script: `
			# Both openjdk and azuljdk provide "jdk"
			# Installing azuljdk with gradle should use azuljdk as the provider
			hermit install azuljdk gradle
			# Verify azuljdk was chosen as the jdk provider
			assert test -L bin/azuljdk.sh
			assert test -L bin/gradle.sh
			# Verify openjdk was NOT installed (proves selection picked azuljdk)
			assert test ! -L bin/openjdk.sh
			`,
		},
		{
			name:         "VirtualRequirementFailsWithAmbiguousProviders",
			preparations: prep{fixture("testenv-virtual"), activate(".")},
			script: `
			# Try to install only gradle without selecting a jdk provider
			# This should fail because both openjdk and azuljdk provide "jdk"
			hermit install gradle 2>&1 | grep -q "multiple packages satisfy"
			`,
			fails: true,
		},
		{
			name:         "EnvironmentsWithOverlappingEnvVariablesCanBeSwitched",
			preparations: prep{fixture("overlapping_envs")},
			script: `
			. env1/bin/activate-hermit
			assert test "$FOO" = "BAR"

			. env2/bin/activate-hermit
			assert test "$FOO" = "BAR"
			`,
		},
		{
			name:         "InheritsEnvVariables",
			preparations: prep{fixture("environment_inheritance"), activate("child_environment")},
			script:       `echo "${OVERWRITTEN} - ${NOT_OVERWRITTEN}"`,
			expectations: exp{outputContains("child - parent")},
		},
		{
			name:         "InheritanceOverwritesBinaries",
			preparations: prep{fixture("environment_inheritance"), activate(".")},
			script: `
			hermit install binary
			. child_environment/bin/activate-hermit
			assert test "$(binary.sh)" = "Running from parent"

			hermit install binary
			assert test "$(binary.sh)" = "Running from child"
			`,
		},
		{
			name:         "IndirectExecutionFromParentEnvLoadsCorrectEnvVars",
			preparations: prep{fixture("environment_inheritance"), activate(".")},
			// This test covers the nested environment case wherein:
			//  - a binary executed in a parent environment relies on environment
			//    variables set by a separate package Foo
			//  - package Foo is provided by both the parent and child
			//    environments
			script: `
			hermit install envprovider-1.0.0
			hermit install parentbin

			# Install before activating because automatic env var updates
			# only work when at least one second has passed since the HERMIT_ENV
			# dir was modified.
			./child_environment/bin/hermit install envprovider-1.0.1
			. child_environment/bin/activate-hermit

			assert test "$VARIABLE" = "1.0.1"
			assert test "$(parentbin.sh)" = "parentenv: envprovider-1.0.0"
			`,
		},
		{
			name:         "MissingActivateFishShellFileIsValidEnv",
			preparations: prep{fixture("testenv1"), activate(".")},
			script:       `hermit validate env .`,
		},
		{
			name:         "owie",
			preparations: prep{fixture("testenv1")},
			script: `
			./bin/hermit install testbin1
			. bin/activate-hermit
			assert test "$ESCAPED" = '${DONT_EXPAND_ME}'
			assert test "$MY_TEMPLATE" = '$FOO'
			`,
		},
		{
			name:         "Bundle",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
			pwd
			hermit install testbin1
			hermit bundle ../hermit-bundle-test
			assert test -x ../hermit-bundle-test/bin/testbin1
			`,
		},
		{
			name:         "ActivateHookIsCalled",
			preparations: prep{fixture("testenv1")},
			script: `
				# Define the activate hook before sourcing
				hermit_on_activate() { HOOK_ACTIVATED="yes"; }
				. bin/activate-hermit
				assert test "${HOOK_ACTIVATED:-}" = "yes"
			`,
		},
		{
			name:         "DeactivateHookIsCalled",
			preparations: prep{fixture("testenv1")},
			script: `
				# Define both hooks
				hermit_on_activate() { HOOK_ACTIVATED="yes"; }
				hermit_on_deactivate() { HOOK_DEACTIVATED="yes"; }
				. bin/activate-hermit
				assert test "${HOOK_ACTIVATED:-}" = "yes"
				deactivate-hermit
				assert test "${HOOK_DEACTIVATED:-}" = "yes"
			`,
		},
		{
			name:         "HooksCanAccessHermitEnv",
			preparations: prep{fixture("testenv1")},
			script: `
				hermit_on_activate() { CAPTURED_HERMIT_ENV="$HERMIT_ENV"; }
				. bin/activate-hermit
				assert test -n "${CAPTURED_HERMIT_ENV:-}"
				assert test "$CAPTURED_HERMIT_ENV" = "$HERMIT_ENV"
			`,
		},
		{
			name:         "MissingHooksDoNotCauseErrors",
			preparations: prep{fixture("testenv1")},
			script: `
				# Don't define any hooks - should work normally
				. bin/activate-hermit
				assert test -n "$HERMIT_ENV"
				deactivate-hermit
				assert test -z "${HERMIT_ENV:-}"
			`,
		},
		{
			name:         "HooksWorkWhenSwitchingEnvironments",
			preparations: prep{allFixtures("testenv1", "testenv2")},
			script: `
				# Define hooks that track which environment was activated
				hermit_on_activate() { LAST_ACTIVATED="$HERMIT_ENV"; }
				hermit_on_deactivate() { HOOK_DEACTIVATED="yes"; }

				. testenv1/bin/activate-hermit
				assert test "${LAST_ACTIVATED:-}" = "$PWD/testenv1"

				. testenv2/bin/activate-hermit
				# Deactivate hook should have been called when switching
				assert test "${HOOK_DEACTIVATED:-}" = "yes"
				# Activate hook should have been called for testenv2
				assert test "${LAST_ACTIVATED:-}" = "$PWD/testenv2"
			`,
		},
		{
			name:         "HooksCanModifyEnvironment",
			preparations: prep{fixture("testenv1")},
			script: `
				hermit_on_activate() {
					CUSTOM_VAR="custom_value"
					PATH="/custom/path:$PATH"
				}
				. bin/activate-hermit
				assert test "${CUSTOM_VAR:-}" = "custom_value"
				assert echo "$PATH" | grep -q "/custom/path"
			`,
		},
		{
			name:         "DeactivateHookCanSetVariables",
			preparations: prep{fixture("testenv1")},
			script: `
				hermit_on_deactivate() { CLEANUP_DONE="yes"; }
				. bin/activate-hermit
				deactivate-hermit
				assert test "${CLEANUP_DONE:-}" = "yes"
			`,
		},
		{
			name:         "HermitPrependPathIsRespected",
			preparations: prep{fixture("testenv1")},
			script: `
				export HERMIT_PREPEND_PATH="/prepend/first:/prepend/second"
				. bin/activate-hermit
				assert echo "$PATH" | grep -q "^/prepend/first:/prepend/second:"
			`,
		},
		{
			// Hermit hooks can activate an environment before the user's own
			// startup files run (eg. from /etc/zshrc), letting anything they
			// prepend to PATH afterwards (eg. RVM) shadow the environment. zsh
			// re-asserts Hermit's PATH entries at the first prompt.
			name:         "ZshReassertsPathPrecedenceAtFirstPrompt",
			preparations: prep{fixture("testenv1")},
			script: `
				. bin/activate-hermit
				if [ -n "${ZSH_VERSION-}" ]; then
					assert test "${path[1]}" = "${HERMIT_LINK_FARM}"
					assert test "${path[2]}" = "${HERMIT_ENV}/bin"
					PATH="/rvm/bin:$PATH"
					# Run the precmd hooks as an interactive shell would at the next prompt.
					for f in $precmd_functions; do "$f"; done
					assert test "${path[1]}" = "${HERMIT_LINK_FARM}"
					assert test "${path[2]}" = "${HERMIT_ENV}/bin"
					assert test "${path[3]}" = "/rvm/bin"
				fi
			`,
		},
		{
			name:         "ZshKeepsHermitPrependPathFirstWhenReassertingPath",
			preparations: prep{fixture("testenv1")},
			script: `
				export HERMIT_PREPEND_PATH="/prepend/first:/prepend/second"
				. bin/activate-hermit
				if [ -n "${ZSH_VERSION-}" ]; then
					PATH="/rvm/bin:$PATH"
					for f in $precmd_functions; do "$f"; done
					assert test "${path[1]}" = "/prepend/first"
					assert test "${path[2]}" = "/prepend/second"
					assert test "${path[3]}" = "${HERMIT_LINK_FARM}"
					assert test "${path[4]}" = "${HERMIT_ENV}/bin"
					assert test "${path[5]}" = "/rvm/bin"
				fi
			`,
		},
		{
			name: "ZshReassertsPackageEnvironmentAtFirstPrompt",
			script: `
				hermit init --no-git --sources env:///packages .
				mkdir -p packages
				printf 'tool' > packages/tool.txt
				tar -czf packages/tool.tgz -C packages tool.txt
				cat > packages/tool.hcl <<'EOF'
description = "Sets environment variables"
source = "${env}/packages/tool.tgz"
env = {
  PATH: "${env}/.hermit/tool/bin:${PATH}",
  TOOL_HOME: "${env}/.hermit/tool",
}
version "1.0.0" {}
EOF
				./bin/hermit install tool
				export HERMIT_PREPEND_PATH="/prepend/first:/prepend/second"
				. bin/activate-hermit
				expected="/prepend/first:/prepend/second:${HERMIT_ENV}/.hermit/tool/bin:${HERMIT_LINK_FARM}:${HERMIT_ENV}/bin"
				assert test "${PATH#"$expected:"}" != "$PATH"
				if [ -n "${ZSH_VERSION-}" ]; then
					# Simulate startup files that run after activation.
					PATH="/rvm/bin:$PATH"
					export TOOL_HOME=/rvm/tool
					for f in $precmd_functions; do "$f"; done
					assert test "${PATH#"$expected:/rvm/bin:"}" != "$PATH"
					assert test "$TOOL_HOME" = "${HERMIT_ENV}/.hermit/tool"
					# Deactivation restores what the startup files set.
					deactivate-hermit
					assert test "${PATH#/rvm/bin:}" != "$PATH"
					assert test "$TOOL_HOME" = /rvm/tool
				fi
			`,
		},
		{
			// A child bash inherits the environment's variables but not its
			// shell functions, and its startup files may change the environment.
			name: "BashChildShellRestoresEnvironmentAtPrompt",
			script: `
				hermit init --no-git .
				cat > bin/hermit.hcl <<'EOF'
env = {
  "PATH": "${HERMIT_ENV}/tool/bin:${PATH}",
  "TOOL_HOME": "${HERMIT_ENV}/tool",
}
EOF
				. bin/activate-hermit
				bash --norc --noprofile -c '
					eval "$(hermit shell-hooks --print --bash)"
					# Simulate startup files.
					PATH="/rvm/bin:$PATH"
					export TOOL_HOME=/rvm/tool
					eval "$PROMPT_COMMAND"
					type deactivate-hermit > child-functions.txt 2>&1
					printf "%s" "$PATH" > child-PATH.txt
					printf "%s" "$TOOL_HOME" > child-TOOL_HOME.txt
					deactivate-hermit
					printf "%s" "$PATH" > child-deactivated-PATH.txt
					printf "%s" "${TOOL_HOME-}" > child-deactivated-TOOL_HOME.txt
				'
				assert grep -q function child-functions.txt
				expected="${HERMIT_ENV}/tool/bin:${HERMIT_LINK_FARM}:${HERMIT_ENV}/bin:/rvm/bin:"
				assert test "$(cut -c1-${#expected} child-PATH.txt)" = "$expected"
				assert test "$(cat child-TOOL_HOME.txt)" = "${HERMIT_ENV}/tool"
				# Deactivation restores what the startup files set.
				assert test "$(cut -c1-9 child-deactivated-PATH.txt)" = "/rvm/bin:"
				assert test "$(cat child-deactivated-TOOL_HOME.txt)" = /rvm/tool
			`,
		},
		{
			// Hermit's hooks run first in PROMPT_COMMAND, so they must not hide
			// the status of the last command from the user's own prompt command.
			name:         "BashPromptCommandSeesLastExitStatus",
			preparations: prep{fixture("testenv1")},
			script: `
				if [ -n "${ZSH_VERSION-}" ]; then exit 0; fi

				PROMPT_COMMAND='prompt_status=$?'
				. bin/activate-hermit
				(exit 7) || eval "$PROMPT_COMMAND"
				assert test "$prompt_status" = 7
				# The status also survives a refresh of the environment.
				export HERMIT_BIN_CHANGE=0
				(exit 8) || eval "$PROMPT_COMMAND"
				assert test "$HERMIT_BIN_CHANGE" != 0
				assert test "$prompt_status" = 8
				true
				eval "$PROMPT_COMMAND"
				assert test "$prompt_status" = 0
				deactivate-hermit
				assert test "$PROMPT_COMMAND" = 'prompt_status=$?'

				eval "$(hermit shell-hooks --print --bash)"
				(exit 9) || eval "$PROMPT_COMMAND"
				assert test "$prompt_status" = 9
			`,
		},
		{
			name:         "CleanPackagesDoesNotChmodSymlinkTargets",
			preparations: prep{fixture("testenv1"), activate(".")},
			script: `
				target="$PWD/outside-target"
				printf 'unchanged' > "$target"
				chmod 600 "$target"

				package_dir="$HERMIT_STATE_DIR/pkg/malicious-package"
				mkdir -p "$package_dir"
				ln -s "$target" "$package_dir/link"

				hermit clean --packages

				assert test ! -e "$package_dir"
				assert test -e "$target"
				case "$(uname -s)" in
					Darwin) mode=$(stat -f '%Lp' "$target") ;;
					*) mode=$(stat -c '%a' "$target") ;;
				esac
				assert test "$mode" = "600"
			`,
		},

		{
			name: "ActivationRefreshesDueChannelWithoutExecutingStub",
			script: `
                hermit init --no-git --sources env:///packages .
                mkdir -p packages upstream.git
                git -C upstream.git init -q
                git -C upstream.git config user.name 'Hermit Test'
                git -C upstream.git config user.email hermit@example.com
                git -C upstream.git config commit.gpgsign false
                printf first > upstream.git/payload.txt
                git -C upstream.git add payload.txt
                git -C upstream.git commit -qm first
                git -C upstream.git branch -M channel
                cat > packages/fresh.hcl <<'EOF'
description = "Content consumed on activation"
binaries = ["payload.txt"]
on activate {
  run { cmd = "/bin/cp" args = ["${root}/payload.txt", "${env}/observed.txt"] }
}
channel "edge" {
  update = "1h"
  source = "file://${env}/upstream.git#channel"
}
EOF
                printf 'sources = ["env:///packages"]\ninstall-on-activate = ["fresh"]\n' > bin/hermit.hcl
                ./bin/hermit install fresh@edge
                hermit activate . > /dev/null
                assert test "$(cat observed.txt)" = first
                printf second > upstream.git/payload.txt
                git -C upstream.git add payload.txt
                git -C upstream.git commit -qm second
                hermit activate . > /dev/null
                assert test "$(cat observed.txt)" = first
                # Expire the freshness window without sleeping or executing the stub.
                touch -t 200001010000 "$HERMIT_STATE_DIR/metadata/fresh@edge.etag"
                hermit activate . > /dev/null
                assert test "$(cat observed.txt)" = second
            `,
		},
		{
			// Concurrent first uses used to replace the manifest checkout while
			// other processes read it, failing with "unknown package", and to
			// reinstall channel packages while others were installing them.
			name: "ConcurrentFirstUsesFromGitSource",
			script: `
                hermit init --no-git .
                git_commit() {
                  git -C "$1" -c user.name='Hermit Test' -c user.email=hermit@example.com \
                    -c commit.gpgsign=false commit -qm "$2"
                }

                mkdir -p packages upstream.git manifests.git
                printf '#!/bin/sh\necho pinned\n' > packages/pinned
                chmod +x packages/pinned
                tar -czf packages/pinned.tgz -C packages pinned
                git -C upstream.git init -q
                printf '#!/bin/sh\necho channel\n' > upstream.git/channel
                chmod +x upstream.git/channel
                git -C upstream.git add channel
                git_commit upstream.git first
                git -C upstream.git branch -M channel

                git -C manifests.git init -q
                cat > manifests.git/pinned.hcl <<'EOF'
description = "Pinned package"
source = "${env}/packages/pinned.tgz"
binaries = ["pinned"]
version "1.0.0" {}
EOF
                cat > manifests.git/channel.hcl <<'EOF'
description = "Channel package"
binaries = ["channel"]
channel "edge" {
  update = "1h"
  source = "file://${env}/upstream.git#channel"
}
EOF
                git -C manifests.git add .
                git_commit manifests.git manifests
                printf 'sources = ["file://%s/manifests.git"]\n' "$PWD" > bin/hermit.hcl
                ln -s hermit bin/.pinned-1.0.0.pkg
                ln -s .pinned-1.0.0.pkg bin/pinned
                ln -s hermit bin/.channel@edge.pkg
                ln -s .channel@edge.pkg bin/channel

                state_root="$HERMIT_STATE_DIR"
                for round in 1 2 3 4 5; do
                  # Each round starts from an empty state directory.
                  export HERMIT_STATE_DIR="$state_root/round-$round"
                  for i in 1 2 3 4 5 6 7 8; do
                    for tool in pinned channel; do
                      (./bin/$tool > "out-$round-$tool-$i" 2>&1; echo $? > "rc-$round-$tool-$i") &
                    done
                  done
                  wait
                  for i in 1 2 3 4 5 6 7 8; do
                    for tool in pinned channel; do
                      if [ "$(cat "rc-$round-$tool-$i")" != 0 ] || [ "$(cat "out-$round-$tool-$i")" != "$tool" ]; then
                        hermit-send "error: round $round: $tool failed: $(cat "out-$round-$tool-$i")"
                        exit 1
                      fi
                    done
                  done
                  # A first use records the installed channel version instead of reinstalling it.
                  assert test -s "$HERMIT_STATE_DIR/metadata/channel@edge.etag"
                done
            `,
		},
		{
			name:         "InstallOnActivateEnsuresPackagesAreUnpacked",
			preparations: prep{fixture("testenv-install-on-activate"), activate(".")},
			script: `
			with-prompt-hooks hermit install testbin1
			# Clean extracted packages to simulate a fresh clone where
			# stubs exist but the package hasn't been unpacked yet.
			hermit clean --packages
			assert test ! -d "${TESTBIN1_ROOT}"
			# Re-activate; install-on-activate should re-download/unpack.
			. bin/activate-hermit
			assert test -d "${TESTBIN1_ROOT}"
			assert test -x "${TESTBIN1_ROOT}/testbin1"
			`,
		},
	}

	checkForShells(t)
	environ := buildEnviron(t)
	environ = buildAndInjectHermit(t, environ)

	debug := os.Getenv("DEBUG") != ""

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			for _, shell := range shells {
				t.Run(shell[0], func(t *testing.T) {
					stateDir := filepath.Join(t.TempDir(), "state")
					// Ensure the state dir is writeable so it can be deleted.
					t.Cleanup(func() {
						_ = filepath.Walk(stateDir, func(path string, info fs.FileInfo, err error) error {
							if err != nil {
								return err
							}
							if info.IsDir() {
								_ = os.Chmod(path, 0700)
							} else {
								_ = os.Chmod(path, 0600)
							}
							return nil
						})
					})
					dir := filepath.Join(t.TempDir(), "root")
					err := os.MkdirAll(dir, 0700)
					assert.NoError(t, err)
					testEnvars := make([]string, len(environ), len(environ)+2)
					copy(testEnvars, environ)

					// Create a unique empty config file for each test
					userConfigFile := filepath.Join(t.TempDir(), ".hermit.hcl")
					err = os.WriteFile(userConfigFile, []byte(""), 0600)
					assert.NoError(t, err)
					testEnvars = append(testEnvars, "HERMIT_USER_CONFIG="+userConfigFile)
					testEnvars = append(testEnvars, "HERMIT_STATE_DIR="+stateDir)

					prepScript := ""
					for _, prep := range test.preparations {
						fragment := prep(t, dir)
						if fragment != "" {
							prepScript += fragment + "\n"
						}
					}

					// FD 3 is used for the control protocol, allowing the test
					// scripts to communicate with the test harness.
					ctrlr, ctrlw, err := os.Pipe()
					assert.NoError(t, err)
					defer ctrlr.Close()
					defer ctrlw.Close()

					// Read lines of commands from FD 3 and send them to the control channel.
					controlch := make(chan string, 128)
					go func() {
						buf := bufio.NewScanner(ctrlr)
						for buf.Scan() {
							controlch <- buf.Text()
						}
						close(controlch)
					}()

					output := &strings.Builder{}
					var tee io.Writer = output
					if debug {
						tee = io.MultiWriter(output, os.Stderr)
					}

					script := preamble + "\n" + prepScript + "\n" + test.script
					args := append(shell[1:], "-c", script)
					cmd := exec.Command(shell[0], args...)
					cmd.Dir = dir
					cmd.Env = testEnvars
					cmd.ExtraFiles = []*os.File{ctrlw}

					// Start the test script.
					f, err := pty.Start(cmd)
					assert.NoError(t, err)
					defer f.Close()

					//nolint: errcheck // an io error is always returned, ignore it: read /dev/ptmx: input/output error
					io.Copy(tee, f)

					err = cmd.Wait()

					// Close the control FD and apply commands.
					_ = ctrlw.Close()
					for cmd := range controlch {
						parts := strings.SplitN(cmd, ":", 2)
						assert.Equal(t, 2, len(parts), "expected command to be in the form 'command:args'")
						switch parts[0] {
						case "error":
							t.Log(output.String())
							t.Fatal(parts[1])

						default:
							t.Log(output.String())
							t.Fatalf("unknown command: %s", parts[0])
						}
					}
					if test.fails {
						assert.Error(t, err, "%s", output.String())
					} else {
						assert.NoError(t, err, "%s", output.String())
					}
					if debug {
						t.Logf("Output:\n%s", output)
					}

					for _, expectation := range test.expectations {
						expectation(t, dir, output.String())
					}
				})
			}
		})
	}
}

// Build Hermit from source.
func buildAndInjectHermit(t *testing.T, environ []string) (outenviron []string) {
	t.Helper()
	dir := t.TempDir()
	hermitExeDir := filepath.Join(dir, "hermit-local")
	hermitExe := filepath.Join(hermitExeDir, "hermit")
	err := os.Mkdir(hermitExeDir, 0700)
	assert.NoError(t, err)
	t.Logf("Compiling Hermit to %s", hermitExe)
	output, err := exec.Command("go", "build", "-o", hermitExe, "github.com/cashapp/hermit/cmd/hermit").CombinedOutput()
	assert.NoError(t, err, "%s", output)
	outenviron = make([]string, len(environ), len(environ)+1)
	copy(outenviron, environ)
	outenviron = append(outenviron, "HERMIT_EXE="+hermitExe)
	for i, env := range outenviron {
		if strings.HasPrefix(env, "PATH=") {
			outenviron[i] = "PATH=" + hermitExeDir + ":" + env[len("PATH="):]
		}
	}
	return outenviron
}

func checkForShells(t *testing.T) {
	t.Helper()
	for _, shell := range shells {
		_, err := exec.LookPath(shell[0])
		assert.NoError(t, err)
	}
}

func TestBuildEnvironRemovesInheritedLinkFarm(t *testing.T) {
	farm := t.TempDir()
	originalPath := os.Getenv("PATH")
	t.Setenv("HERMIT_ENV_OPS", "")
	t.Setenv("HERMIT_LINK_FARM", farm)
	t.Setenv("PATH", farm+string(os.PathListSeparator)+originalPath)

	environ := envars.Parse(buildEnviron(t))
	assert.Equal(t, "", environ["HERMIT_LINK_FARM"])
	assert.Equal(t, originalPath, environ["PATH"])
}

// Build a clean environment for the tests, removing Hermit env changes if necessary.
func buildEnviron(t *testing.T) []string {
	t.Helper()
	environ := envars.Parse(os.Environ())
	if os.Getenv("HERMIT_ENV_OPS") != "" {
		// Revert Hermit environment variables to their original values.
		ops, err := envars.UnmarshalOps([]byte(os.Getenv("HERMIT_ENV_OPS")))
		assert.NoError(t, err)
		ops = append(ops, &envars.Set{Name: "ACTIVE_HERMIT", Value: os.Getenv("ACTIVE_HERMIT")})
		environ = environ.Revert(os.Getenv("HERMIT_ENV"), ops).Combined()
	}
	// Unactivated stubs export the link farm without HERMIT_ENV_OPS.
	if farm := environ["HERMIT_LINK_FARM"]; farm != "" {
		environ = environ.Revert("", envars.Ops{
			&envars.Prepend{Name: "PATH", Value: farm},
			&envars.Force{Name: "HERMIT_LINK_FARM"},
		}).Combined()
	}
	return append(environ.System(), "PS1=hermit-test> ", "PROMPT=hermit-test> ")
}

// Preparation applied to the test directory before running the test.
//
// Extra setup script fragments can be returned.
type (
	preparation func(t *testing.T, dir string) string
	prep        []preparation
)

func addFile(name, content string) preparation {
	return func(t *testing.T, dir string) string {
		t.Helper()
		err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600)
		assert.NoError(t, err)
		return ""
	}
}

// gitSourceWithHostGit creates a local Git manifest source and a recording Git
// wrapper in a custom directory on the user's PATH.
func gitSourceWithHostGit() preparation {
	return func(t *testing.T, dir string) string {
		t.Helper()
		git, err := exec.LookPath("git")
		assert.NoError(t, err)

		sourceDir := filepath.Join(dir, "source.git")
		assert.NoError(t, os.Mkdir(sourceDir, 0700))
		runGit := func(args ...string) {
			cmd := exec.Command(git, args...) //nolint:noctx
			output, err := cmd.CombinedOutput()
			assert.NoError(t, err, "%s", output)
		}
		runGit("init", "-q", sourceDir)
		assert.NoError(t, os.WriteFile(filepath.Join(sourceDir, "safehelper.hcl"), []byte(`
description = "Package from a safely cloned source"
source = "https://example.com/safehelper-${version}"
version "1.0.0" {}
`), 0600))
		runGit("-C", sourceDir, "add", "safehelper.hcl")
		runGit("-C", sourceDir,
			"-c", "user.name=Hermit",
			"-c", "user.email=hermit@example.com",
			"-c", "commit.gpgsign=false",
			"commit", "-qm", "initial")

		hostBin := t.TempDir()
		hostGit := filepath.Join(hostBin, "git")
		wrapper := fmt.Sprintf("#!/bin/sh\ntouch %s\nexec %s \"$@\"\n",
			shellquote.Join(filepath.Join(dir, "HOST_GIT_USED.txt")), shellquote.Join(git))
		assert.NoError(t, os.WriteFile(hostGit, []byte(wrapper), 0700))
		return fmt.Sprintf("export HOST_GIT=%s\nexport PATH=%s:\"$PATH\"",
			shellquote.Join(hostGit), shellquote.Join(hostBin))
	}
}

// Copy a file from the testdata directory to the test directory.
func copyFile(name string) preparation {
	return func(t *testing.T, dir string) string {
		t.Helper()
		r, err := os.Open(filepath.Join("testdata", name))
		assert.NoError(t, err)
		defer r.Close()
		w, err := os.Create(filepath.Join(dir, name))
		assert.NoError(t, err)
		defer w.Close()
		_, err = io.Copy(w, r)
		assert.NoError(t, err)
		return ""
	}
}

// Copy the specified fixture directory under testdata into the test directory root.
func fixture(fixture string) preparation {
	return fixtureToDir(fixture, ".")
}

// Activate the Hermit environment relative to the test directory.
func activate(relDest string) preparation {
	return func(t *testing.T, dir string) string {
		return fmt.Sprintf(". %s/bin/activate-hermit", relDest)
	}
}

// Copy the specified environment fixture into the test root and activate it.
func activatedFixtureEnv(env string) preparation {
	return func(t *testing.T, dir string) string {
		fixture(env)(t, dir)
		return ". bin/activate-hermit"
	}
}

// Copy all the given fixtures to subdirectories of the test directory.
func allFixtures(fixtures ...string) preparation {
	return func(t *testing.T, dir string) string {
		for _, f := range fixtures {
			fixtureToDir(f, f)(t, dir)
		}
		return ""
	}
}

// Recursively copy a directory from the testdata directory to the test directory.
func fixtureToDir(relSource string, relDest string) preparation {
	return func(t *testing.T, dir string) string {
		source := filepath.Join("testdata", relSource)
		err := filepath.Walk(source, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			dest := filepath.Join(dir, relDest, path[len(source):])
			if info.IsDir() {
				return os.MkdirAll(dest, 0700)
			}
			r, err := os.Open(path)
			if err != nil {
				return errors.Wrap(err, "failed to open source")
			}
			defer r.Close()
			w, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY, info.Mode())
			if err != nil {
				return errors.Wrap(err, "failed to create dest")
			}
			defer w.Close()
			_, err = io.Copy(w, r)
			if err != nil {
				return errors.Wrap(err, "failed to copy")
			}
			return nil
		})
		assert.NoError(t, err)
		return ""
	}
}

// An expectation that must be met after running a test.
type (
	expectation func(t *testing.T, dir, stdout string)
	exp         []expectation
)

// Verify that the given paths exist in the test directory.
func filesExist(paths ...string) expectation {
	return func(t *testing.T, dir, stdout string) {
		t.Helper()
		for _, path := range paths {
			_, err := os.Stat(filepath.Join(dir, path))
			assert.NoError(t, err)
		}
	}
}

// Verify that the file under the test directory contains the given content.
func fileContains(path, regex string) expectation {
	return func(t *testing.T, dir, stdout string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, path))
		assert.NoError(t, err)
		assert.True(t, regexp.MustCompile(regex).Match(data))
	}
}

// Verify that the file under the test directory does not contain the given content.
func fileDoesNotContain(path, regex string) expectation {
	return func(t *testing.T, dir, stdout string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, path))
		assert.NoError(t, err)
		assert.False(t, regexp.MustCompile(regex).Match(data),
			"file '%s' contents should not contain '%s' and didn't.  Contents was \n%s)", path, regex, data)
	}
}

// Verify that the output of the test script contains the given text.
func outputContains(text string) expectation {
	return func(t *testing.T, dir, output string) {
		t.Helper()
		assert.Contains(t, output, text, "%s", output)
	}
}

package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMakefileUsesProjectVitest(t *testing.T) {
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	const lock = `{"lockfileVersion":3}`
	const localVitest = `#!/bin/sh
if [ "$#" -ne 3 ] || [ "$1" != run ] || [ "$2" != --reporter=junit ] || [ "$3" != "--outputFile=$JUNIT_OUTPUT_FILE" ]; then exit 98; fi
printf 'local vitest\n' >> "$FIXTURE_CALLS"
printf '<testsuite><testcase classname="fixture" name="passed"/></testsuite>\n' > "$JUNIT_OUTPUT_FILE"
`
	for _, tt := range []struct {
		name, marker string
		mode         os.FileMode
		install      bool
	}{
		{"matching lock and executable", fmt.Sprintf("%x", sha256.Sum256([]byte(lock))), 0700, false},
		{"changed lock", fmt.Sprintf("%x", sha256.Sum256([]byte("old lock"))), 0700, true},
		{"missing marker", "", 0700, true},
		{"missing executable", fmt.Sprintf("%x", sha256.Sum256([]byte(lock))), 0, true},
		{"nonexecutable local Vitest", fmt.Sprintf("%x", sha256.Sum256([]byte(lock))), 0600, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, text string, mode os.FileMode) {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
			}
			const project = "packages/shared-ts/"
			write("Makefile", string(makefile), 0600)
			write("protocol/.keep", "", 0600)
			packageJSON, err := os.ReadFile("../../" + project + "package.json")
			if errors.Is(err, os.ErrNotExist) {
				// Ticket 01 ships the harness before the frontend package exists.
				packageJSON = []byte(`{"scripts":{"test:junit": "./node_modules/.bin/vitest run --reporter=junit"}}`)
				err = nil
			}
			if err != nil || !strings.Contains(string(packageJSON), `"test:junit": "./node_modules/.bin/vitest run`) {
				t.Fatalf("package does not explicitly invoke local Vitest: %v", err)
			}
			write(project+"package.json", string(packageJSON), 0600)
			write(project+"package-lock.json", lock, 0600)
			if tt.marker != "" {
				write(project+"node_modules/.evernet-lock.sha256", tt.marker+"\n", 0600)
			}
			if tt.mode != 0 {
				write(project+"node_modules/.bin/vitest", localVitest, tt.mode)
			}
			write("fixture-vitest", localVitest, 0700)
			write("path/npm", `#!/bin/sh
case "$*" in
  'ci --prefer-offline --no-audit --no-fund')
    printf 'ci\n' >> "$FIXTURE_CALLS"
    rm -rf node_modules
    mkdir -p node_modules/.bin
    cp "$FIXTURE_VITEST" node_modules/.bin/vitest ;;
  'run build') printf 'build\n' >> "$FIXTURE_CALLS" ;;
  'run test:junit')
    printf 'test:junit\n' >> "$FIXTURE_CALLS"
    ./node_modules/.bin/vitest run --reporter=junit --outputFile="$JUNIT_OUTPUT_FILE" ;;
  *) exit 99 ;;
esac
`, 0700)
			write("path/go", `#!/bin/sh
case "$1" in
  test) exit 0 ;;
  run) shift 2 ;;
  *) exit 99 ;;
esac
printf '%s\n' "$@" > "$FIXTURE_MERGE_ARGS"
while [ "$1" != -out ]; do shift; done
printf '<testsuites/>\n' > "$2"
`, 0700)
			for _, name := range []string{"npx", "vitest"} {
				write("path/"+name, "#!/bin/sh\n: > \"$FIXTURE_GLOBAL\"\nexit 99\n", 0700)
			}
			report := filepath.Join(dir, "result.xml")
			global := filepath.Join(dir, "global-ran")
			calls := filepath.Join(dir, "calls")
			args := filepath.Join(dir, "merge-args")
			command := exec.Command("make", "test", "JUNIT_XML="+report)
			command.Dir = dir
			command.Env = append(os.Environ(), "MAKEFLAGS=", "MFLAGS=",
				"PATH="+filepath.Join(dir, "path")+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FIXTURE_GLOBAL="+global, "FIXTURE_CALLS="+calls, "FIXTURE_MERGE_ARGS="+args,
				"FIXTURE_VITEST="+filepath.Join(dir, "fixture-vitest"))
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("make failed: %v\n%s", err, output)
			}
			if _, err := os.Stat(global); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("Make tried a PATH Vitest or npx")
			}
			want := "build\ntest:junit\nlocal vitest\n"
			if tt.install {
				want = "ci\n" + want
			}
			if log, err := os.ReadFile(calls); err != nil || string(log) != want {
				t.Fatalf("npm calls = %q (%v), want %q", log, err, want)
			}
			if marker, err := os.ReadFile(filepath.Join(dir, project, "node_modules/.evernet-lock.sha256")); err != nil || string(marker) != fmt.Sprintf("%x\n", sha256.Sum256([]byte(lock))) {
				t.Fatalf("lock marker = %q (%v)", marker, err)
			}
			payload, err := os.ReadFile(args)
			if err != nil || !strings.Contains(string(payload), "-out\n"+report+"\n") || !strings.Contains(string(payload), "junit=0=packages/shared-ts=") {
				t.Fatalf("merger did not receive the Vitest report and final output path: %s (%v)", payload, err)
			}
		})
	}
}

func TestMakefilePreparesChromium(t *testing.T) {
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	// Ticket 01 tests Make's launcher interface before the desktop package exists.
	// Ticket 03's browser tests exercise its real Playwright launcher.
	const launcher = `
import { spawnSync } from 'node:child_process'
import { accessSync, constants, statSync } from 'node:fs'
import { resolve } from 'node:path'

export function executableChromiumPaths(candidates) {
  return candidates.filter(Boolean).map((path) => resolve(path)).filter((path) => {
    try {
      accessSync(path, constants.X_OK)
      return statSync(path).isFile()
    } catch {
      return false
    }
  })
}

export async function launchFirstChromium(paths) {
  for (const executablePath of paths) {
    const result = spawnSync(executablePath, ['--headless'], { timeout: 8000, stdio: 'ignore' })
    if (result.status === 0) {
      return { browser: { async close() {} }, executablePath }
    }
  }
  throw new Error('No fixture browser could start')
}
`
	const firstCache = "browser cache/chromium-1200/chrome-linux64/chrome"
	const secondCache = "browser cache/chromium-1234/chrome-linux64/chrome"
	const xdgCache = "xdg cache/ms-playwright/chromium-1234/chrome-linux64/chrome"
	for _, tt := range []struct {
		name, platform, project, browser string
		executable                       bool
		broken, alternatives             []string
	}{
		{"explicit path", "Linux", "apps/desktop/web", "custom/Chromium Browser", true, nil, []string{secondCache, xdgCache}},
		{"configured cache", "Linux", "packages/shared-ts", secondCache, true, nil, []string{xdgCache}},
		{"macOS cache", "Darwin", "apps/desktop/web", "home/Library/Caches/ms-playwright/chromium-1234/chrome-mac-arm64/Google Chrome for Testing.app/Contents/MacOS/Google Chrome for Testing", true, nil, []string{xdgCache}},
		{"Linux XDG cache only", "Linux", "apps/desktop/web", xdgCache, true, nil, nil},
		{"Linux headless cache", "Linux", "apps/desktop/web", "home/.cache/ms-playwright/chromium_headless_shell-1234/chrome-headless-shell-linux64/chrome-headless-shell", true, nil, nil},
		{"system on PATH", "Linux", "apps/desktop/web", "path/chromium-browser", true, nil, nil},
		{"macOS system app", "Darwin", "apps/desktop/web", "Applications/Google Chrome.app/Contents/MacOS/Google Chrome", true, nil, []string{xdgCache}},
		{"missing browser", "Linux", "apps/desktop/web", "", false, nil, nil},
		{"nonexecutable cache", "Linux", "apps/desktop/web", secondCache, false, nil, nil},
		{"broken first cache", "Linux", "apps/desktop/web", secondCache, true, []string{firstCache}, nil},
		{"version works but launch fails", "Linux", "apps/desktop/web", secondCache, true, nil, nil},
		{"broken candidates require locked install", "Linux", "apps/desktop/web", "", false, []string{firstCache, secondCache, "path/chromium-browser"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, text string, mode os.FileMode) {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
			}
			write("Makefile", string(makefile), 0600)
			write("protocol/.keep", "", 0600)
			write(tt.project+"/package.json", `{"devDependencies":{"playwright-core":"1.62.1"}}`, 0600)
			write(tt.project+"/package-lock.json", `{"lockfileVersion":3}`, 0600)
			write(tt.project+"/src/chromium-launch.mts", launcher, 0600)
			write("path/go", "#!/bin/sh\nexit 0\n", 0700)
			write("path/uname", "#!/bin/sh\n[ \"$1\" = -s ] || exit 99\nprintf '%s\\n' \""+tt.platform+"\"\n", 0700)
			write("fixture-playwright", `#!/bin/sh
[ "$#" -eq 2 ] && [ "$1" = install ] && [ "$2" = chromium ] || exit 98
printf 'install chromium\n' >> "$FIXTURE_CALLS"
`, 0700)
			write("path/npm", `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$FIXTURE_CALLS"
case "$*" in
  'ci --prefer-offline --no-audit --no-fund')
    [ "${PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD:-}" = 1 ]
    mkdir -p node_modules/.bin
    cp "$FIXTURE_PLAYWRIGHT" node_modules/.bin/playwright-core
    cp "$FIXTURE_VITEST" node_modules/.bin/vitest ;;
  'run build') ;;
  'run test:junit') [ "${CHROMIUM_PATH:-}" = "$FIXTURE_CHROMIUM" ] ;;
  *) exit 99 ;;
esac
`, 0700)
			write("fixture-vitest", "#!/bin/sh\nexit 0\n", 0700)

			// Keep the host's browsers out of PATH without hiding the recipe's tools.
			checksum := "sha256sum"
			if _, err := exec.LookPath(checksum); err != nil {
				checksum = "shasum"
			}
			binDir := filepath.Join(dir, "path")
			for _, name := range []string{"cat", "cp", "mkdir", "mktemp", "node", "rm", "tr", checksum} {
				path, err := exec.LookPath(name)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path, filepath.Join(binDir, name)); err != nil {
					t.Fatal(err)
				}
			}

			for _, path := range tt.broken {
				write(path, "#!/bin/sh\nexit 1\n", 0700)
			}
			probe := filepath.Join(dir, "failed-browser-probe")
			if tt.name == "version works but launch fails" {
				t.Cleanup(func() {
					if log, err := os.ReadFile(probe); err != nil || string(log) != "--headless\n" {
						t.Errorf("first browser startup arguments = %q (%v), want --headless", log, err)
					}
				})
				write(firstCache, `#!/bin/sh
if [ "$1" = --version ]; then
  printf 'Chromium 151.0.7922.34\n'
  exit 0
fi
printf '%s\n' "$1" > "$FIXTURE_PROBE"
exit 45
`, 0700)
			}
			const browser = `#!/bin/sh
case "$1" in
  --version) printf 'Chromium 151.0.7922.34\n' ;;
  --headless) exit 0 ;;
  *) exit 99 ;;
esac
`
			for _, path := range tt.alternatives {
				write(path, browser, 0700)
			}
			var explicit, selected string
			if tt.browser != "" {
				mode := os.FileMode(0600)
				if tt.executable {
					mode = 0700
					selected = filepath.Join(dir, tt.browser)
				}
				write(tt.browser, browser, mode)
				if tt.name == "explicit path" {
					explicit = selected
				}
			}
			calls := filepath.Join(dir, "calls")
			command := exec.Command("make", "test", "chromium_applications_dir="+filepath.Join(dir, "Applications"))
			command.Dir = dir
			command.Env = []string{
				"HOME=" + filepath.Join(dir, "home"), "PATH=" + binDir,
				"XDG_CACHE_HOME=" + filepath.Join(dir, "xdg cache"),
				"PLAYWRIGHT_BROWSERS_PATH=" + filepath.Join(dir, "browser cache"),
				"FIXTURE_CALLS=" + calls, "FIXTURE_CHROMIUM=" + selected,
				"FIXTURE_PROBE=" + probe,
				"FIXTURE_PLAYWRIGHT=" + filepath.Join(dir, "fixture-playwright"),
				"FIXTURE_VITEST=" + filepath.Join(dir, "fixture-vitest"),
			}
			if explicit != "" {
				command.Env = append(command.Env, "CHROMIUM_PATH="+explicit)
			}
			if output, err := command.CombinedOutput(); err != nil {
				log, _ := os.ReadFile(calls)
				t.Fatalf("make failed: %v\n%s\ncalls:\n%s", err, output, log)
			}
			want := "ci --prefer-offline --no-audit --no-fund\n"
			if !tt.executable {
				want += "install chromium\n"
			}
			want += "run build\nrun test:junit\n"
			if log, err := os.ReadFile(calls); err != nil || string(log) != want {
				t.Fatalf("runner calls = %q (%v), want %q", log, err, want)
			}
		})
	}
}

func TestMakefileCargoTarget(t *testing.T) {
	dir := t.TempDir()
	makefile, err := filepath.Abs("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"protocol", "core/rust"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"core/rust/Cargo.toml": "",
		"core/rust/Cargo.lock": "",
		"go": `#!/bin/sh
[ -z "$EVERNET_TEST_HELPER_BIN" ]
`,
		"cargo": `#!/bin/sh
set -eu
[ "$1" = test ]
mkdir -p "$CARGO_TARGET_DIR"
cd "$CARGO_TARGET_DIR"
pwd > "$FIXTURE/target"
echo run >> calls
exit "$TEST_STATUS"
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise the temporary fallback even on hosts with evernet-cache installed.
	for _, name := range []string{"make", "sh", "mkdir", "mktemp", "cat", "rm"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("FIXTURE", dir)
	t.Setenv("EVERNET_TEST_HELPER_BIN", "")
	t.Setenv("MAKEFLAGS", "")
	t.Setenv("CARGO_TARGET_DIR", "")
	run := func(status string, args ...string) string {
		t.Helper()
		command := exec.Command("make", append([]string{"-f", makefile, "test"}, args...)...)
		command.Dir = dir
		command.Env = append(command.Environ(), "TEST_STATUS="+status)
		if out, err := command.CombinedOutput(); (err != nil) != (status != "0") {
			t.Fatalf("cargo status %s: make returned %v\n%s", status, err, out)
		}
		target, err := os.ReadFile(filepath.Join(dir, "target"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(string(target), "\n")
	}

	cache := filepath.Join(dir, "cargo cache")
	if got := run("0", "CARGO_TARGET_DIR=cargo cache"); got != cache {
		t.Fatalf("cargo used %q, want %q", got, cache)
	}
	t.Setenv("CARGO_TARGET_DIR", cache)
	run("1")
	if calls, err := os.ReadFile(filepath.Join(cache, "calls")); err != nil || string(calls) != "run\nrun\n" {
		t.Fatalf("cargo calls in persistent target: %q, %v", calls, err)
	}
	if err := os.Unsetenv("CARGO_TARGET_DIR"); err != nil {
		t.Fatal(err)
	}
	for _, arg := range [][]string{{"CARGO_TARGET_DIR="}, nil} {
		target := run("0", arg...)
		if target == "" {
			t.Fatal("missing temporary target")
		}
		if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temporary target %q was not cleaned up: %v", target, err)
		}
	}
}

func TestMakefileCargoSlotAndHelper(t *testing.T) {
	makefile, err := filepath.Abs("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, want     string
		status         int
		externalTarget bool
	}{
		{"cache slot", "built", 0, false},
		{"caller target", "built", 0, true},
		{"caller helper", "caller", 0, false},
		{"failure after helper", "built", 101, false},
		{"failure before helper", "fallback", 101, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"protocol/.keep":                       "",
				"core/rust/Cargo.toml":                 "",
				"core/rust/Cargo.lock":                 "",
				"packages/shared-ts/package.json":      "{}",
				"packages/shared-ts/package-lock.json": "{}",
				"apps/desktop/web/package.json":        "{}",
				"apps/desktop/web/package-lock.json":   "{}",
				"caller helper":                        "#!/bin/sh\necho caller\n",
				"evernet-cache": `#!/bin/sh
set -eu
[ -z "${CARGO_TARGET_DIR:-}" ]
mkdir "$FIXTURE/locked"
export CARGO_TARGET_DIR="$FIXTURE/cache slot" INSIDE_CACHE=1
status=0
"$@" || status=$?
rm -rf "$CARGO_TARGET_DIR"
rmdir "$FIXTURE/locked"
exit "$status"
`,
				"cargo": `#!/bin/sh
set -eu
[ "$*" = "test --workspace --no-fail-fast --locked" ]
if [ "$CARGO_TARGET_DIR" = "$FIXTURE/cache slot" ]; then
  [ -d "$FIXTURE/locked" ]
else
  [ "$CARGO_TARGET_DIR" = "$FIXTURE/external target" ]
fi
if [ "$EXPECTED" = fallback ]; then exit "$TEST_STATUS"; fi
mkdir -p "$CARGO_TARGET_DIR/debug"
printf '#!/bin/sh\necho built\n' > "$CARGO_TARGET_DIR/debug/evernet-matrix-helper"
chmod +x "$CARGO_TARGET_DIR/debug/evernet-matrix-helper"
exit "$TEST_STATUS"
`,
				"go": `#!/bin/sh
set -eu
if [ "$1" = test ] && [ "$PWD" = "$FIXTURE" ] && [ "$EXPECTED" = fallback ]; then
  [ -z "${EVERNET_TEST_HELPER_BIN:-}" ]
  [ "$INSIDE_CACHE" = 1 ]
  [ -d "$FIXTURE/locked" ]
  [ "$CARGO_TARGET_DIR" = "$FIXTURE/cache slot" ]
  echo fallback > "$FIXTURE/result"
  exit 0
fi
[ -z "${INSIDE_CACHE:-}" ]
if [ "$PWD" = "$FIXTURE" ]; then [ ! -d "$FIXTURE/locked" ]; fi
if [ "$1" = run ]; then printf '%s\n' "$@" > "$FIXTURE/merge-args"; fi
if [ "$1" = test ] && [ "$PWD" = "$FIXTURE" ]; then
  if [ "$EXPECTED" = caller ]; then
    [ "$EVERNET_TEST_HELPER_BIN" = "$FIXTURE/caller helper" ]
  else
    [ "$EVERNET_TEST_HELPER_BIN" = "${NODE_COMPILE_CACHE%/*}/evernet-matrix-helper" ]
  fi
  "$EVERNET_TEST_HELPER_BIN" > "$FIXTURE/result"
fi
`,
				"npm": `#!/bin/sh
set -eu
[ -z "${INSIDE_CACHE:-}" ]
if [ "$1" = ci ]; then
  mkdir -p node_modules/.bin
  cp "$FIXTURE/npm" node_modules/.bin/vitest
fi
`,
			} {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("make", "-f", makefile, "test")
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"FIXTURE=" + dir, "EXPECTED=" + tc.want, fmt.Sprintf("TEST_STATUS=%d", tc.status)}
			if tc.externalTarget {
				cmd.Env = append(cmd.Env, "CARGO_TARGET_DIR="+filepath.Join(dir, "external target"))
			}
			if tc.want == "caller" {
				cmd.Env = append(cmd.Env, "EVERNET_TEST_HELPER_BIN="+filepath.Join(dir, "caller helper"))
			}
			out, err := cmd.CombinedOutput()
			if (err != nil) != (tc.status != 0) {
				t.Fatalf("make test: %v\n%s", err, out)
			}
			args, err := os.ReadFile(filepath.Join(dir, "merge-args"))
			if err != nil || !strings.Contains(string(args), fmt.Sprintf("rust=%d=rust=", tc.status)) ||
				!strings.Contains(string(args), "go=0=go/root=") {
				t.Fatalf("unexpected runner statuses: %s (%v)\n%s", args, err, out)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "result")); err != nil || string(got) != tc.want+"\n" {
				t.Fatalf("root helper output = %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}

func TestMakefileVerifyS4Run(t *testing.T) {
	for _, tc := range []struct{ filter, want string }{
		{"", "^TestS4Live$"},
		{"chat_kick", "^TestS4Live$/^(chat_kick)$"},
		{"chat_.*|private_files", "^TestS4Live$/^(chat_.*|private_files)$"},
	} {
		args := []string{"-n", "verify-s4"}
		if tc.filter != "" {
			args = append(args, "VERIFY_S4_RUN="+tc.filter)
		}
		cmd := exec.Command("make", args...)
		cmd.Dir = "../.."
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "-run '"+tc.want+"' -args") {
			t.Errorf("filter %q: expected %q, got %s (%v)", tc.filter, tc.want, out, err)
		}
	}
}

func TestMakefileTestLanes(t *testing.T) {
	makefile, err := filepath.Abs("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	mergeBin := filepath.Join(t.TempDir(), "junitmerge")
	if out, err := exec.Command("go", "build", "-o", mergeBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("building junitmerge: %v\n%s", err, out)
	}
	const runner = `#!/bin/sh
set -eu
case "${0##*/}" in
  go)
    if [ "$1" = run ]; then
      [ "$2" = ./tools/junitmerge ] && [ "$3" = -check ] || exit 91
      shift 2
      exec "$MERGER" "$@"
    fi
    if [ "$PWD" = "$FIXTURE" ]; then
      name=root
      test -f "$FIXTURE/rust.done"
    else
      name=protocol
    fi ;;
  cargo) name=rust ;;
  npm)
    case "$PWD" in
      */shared-ts) name=shared ;;
      */web) name=desktop; test -f "$FIXTURE/shared.done" ;;
    esac
    case "$1 $2" in
      'ci --prefer-offline') mkdir -p node_modules/.bin; cp "$0" node_modules/.bin/vitest; exit ;;
      'run build') exit 0 ;;
      'run test:junit') ;;
      *) exit 92 ;;
    esac ;;
esac
cd "$FIXTURE"
echo "start $name" >> events
touch "$name.started"
# Require the first wave to rendezvous before any member can finish.
if [ "$EVERNET_TEST_JOBS" != 1 ]; then
  for peer in protocol rust shared; do
    if [ "$EVERNET_TEST_JOBS" = 2 ] && [ "$peer" = shared ]; then break; fi
    attempts=0
    until [ -f "$peer.started" ]; do
      attempts=$((attempts+1))
      [ "$attempts" -lt 200 ] || exit 93
      sleep 0.02
    done
  done
fi
case "$name" in
  protocol|root)
    printf '{"Action":"pass","Package":"%s","Test":"case-%s"}\n' "$name" "$name"
    printf '{"Action":"pass","Package":"%s"}\n' "$name" ;;
  rust)
    echo '     Running unittests src/lib.rs (/target/debug/deps/fixture-abc)'
    echo 'running 1 test'
    echo 'test case-rust ... ok'
    echo 'test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out' ;;
  shared|desktop)
    id=$name
    if [ "$FAIL" = duplicate ]; then id=shared; fi
    printf '<testsuite name="%s"><testcase classname="ts" name="case-%s"/></testsuite>\n' "$name" "$id" > "$JUNIT_OUTPUT_FILE" ;;
esac
echo "end $name" >> events
touch "$name.done"
if [ "$FAIL" = "$name" ] || [ "$FAIL" = all ]; then
  echo "failure from $name" >&2
  exit 7
fi
`
	order := []string{"protocol", "root", "rust", "shared", "desktop"}
	for _, tc := range []struct{ jobs, fail string }{
		{"1", ""}, {"2", ""}, {"3", ""},
		{"3", "protocol"}, {"3", "root"}, {"3", "rust"}, {"3", "shared"}, {"3", "desktop"},
		{"3", "all"}, {"3", "duplicate"},
	} {
		t.Run("jobs="+tc.jobs+"/fail="+tc.fail, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{
				"go": runner, "cargo": runner, "npm": runner,
				"protocol/.keep": "", "core/rust/Cargo.toml": "", "core/rust/Cargo.lock": "",
				"packages/shared-ts/package.json": "{}", "packages/shared-ts/package-lock.json": "{}",
				"apps/desktop/web/package.json": "{}", "apps/desktop/web/package-lock.json": "{}",
			} {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("make", "-f", makefile, "test", "EVERNET_TEST_JOBS="+tc.jobs)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"FIXTURE=" + dir, "MERGER=" + mergeBin, "FAIL=" + tc.fail, "CARGO_TARGET_DIR=" + dir + "/target"}
			out, err := cmd.CombinedOutput()
			if (err != nil) != (tc.fail != "") {
				t.Fatalf("unexpected make result: %v\n%s", err, out)
			}
			if tc.fail == "duplicate" {
				if !strings.Contains(string(out), "duplicate test ID ts::case-shared") {
					t.Fatalf("expected duplicate ID error: %s", out)
				}
				return
			}
			events, err := os.ReadFile(filepath.Join(dir, "events"))
			if err != nil {
				t.Fatal(err)
			}
			active, peak := 0, 0
			for _, event := range strings.Split(strings.TrimSpace(string(events)), "\n") {
				if strings.HasPrefix(event, "start ") {
					active++
					peak = max(peak, active)
				} else {
					active--
				}
			}
			if active != 0 || fmt.Sprint(peak) != tc.jobs {
				t.Fatalf("unexpected concurrency:\n%s", events)
			}
			report, err := os.ReadFile(filepath.Join(dir, "junit.xml"))
			if err != nil {
				t.Fatalf("missing report: %v\n%s", err, out)
			}
			xml, logs := string(report), string(out)
			for _, name := range order {
				var found bool
				_, xml, found = strings.Cut(xml, `name="case-`+name+`"`)
				if !found {
					t.Fatalf("missing or misordered %s:\n%s\n%s", name, report, out)
				}
				if tc.fail == name || tc.fail == "all" {
					_, logs, found = strings.Cut(logs, "failure from "+name)
					if !found {
						t.Fatalf("missing or misordered failure for %s:\n%s", name, out)
					}
				}
			}
		})
	}
}

func TestMakefileInterruptStopsDescendants(t *testing.T) {
	makefile, err := filepath.Abs("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	const runner = `#!/bin/sh
start_child() {
  sh -c 'trap "" TERM; echo "$$" > "$TMPDIR/child"; exec sleep 60' &
}
if [ "$LATE" = yes ]; then
  (trap '' TERM; exec sleep 60) &
  trap 'trap "" TERM; start_child; exit 0' TERM
  touch "$TMPDIR/ready"
else
  start_child
fi
wait
`
	for _, tc := range []struct {
		signal      syscall.Signal
		late, ready string
	}{
		{syscall.SIGINT, "no", "child"},
		{syscall.SIGTERM, "yes", "ready"},
	} {
		t.Run(tc.signal.String(), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "protocol"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "go"), []byte(runner), 0700); err != nil {
				t.Fatal(err)
			}
			const remove = `#!/bin/sh
if read -r pid < "$TMPDIR/child"; then
  ps -o stat= -p "$pid" > "$TMPDIR/state-at-removal"
fi
exec /bin/rm "$@"
`
			if err := os.WriteFile(filepath.Join(dir, "rm"), []byte(remove), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("make", "-f", makefile, "test", "EVERNET_TEST_JOBS=1")
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "TMPDIR=" + dir, "LATE=" + tc.late}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			timeout := time.After(5 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, tc.ready)); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("make exited before runner started: %v", err)
				case <-timeout:
					t.Fatal("runner did not start")
				case <-time.After(10 * time.Millisecond):
				}
			}
			// Ctrl-C reaches the entire foreground group. Make forwards TERM itself.
			pid := cmd.Process.Pid
			if tc.signal == syscall.SIGINT {
				pid = -pid
			}
			if err := syscall.Kill(pid, tc.signal); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("interrupted make succeeded")
				}
			case <-timeout:
				t.Fatal("make hung during cleanup")
			}
			child, err := os.ReadFile(filepath.Join(dir, "child"))
			if err != nil {
				t.Fatal(err)
			}
			var childPID int
			if _, err := fmt.Sscan(string(child), &childPID); err != nil {
				t.Fatal(err)
			}
			state, err := os.ReadFile(filepath.Join(dir, "state-at-removal"))
			if status := strings.TrimSpace(string(state)); err != nil || (status != "" && !strings.HasPrefix(status, "Z")) {
				syscall.Kill(childPID, syscall.SIGKILL)
				t.Fatalf("descendant %d at temporary directory removal: %q (%v)", childPID, status, err)
			}
			// An orphan may take a moment to be reaped after make exits.
			deadline := time.Now().Add(time.Second)
			for !errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH) {
				if time.Now().After(deadline) {
					t.Fatalf("descendant %d survived cleanup", childPID)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if dirs, err := filepath.Glob(filepath.Join(dir, "evernet-test.*")); err != nil || len(dirs) != 0 {
				t.Errorf("temporary directories after cleanup: %v (%v)", dirs, err)
			}
		})
	}
}

func TestMakefileRejectsInvalidJobs(t *testing.T) {
	for _, jobs := range []string{"", "0", "-1", "1.5", "auto"} {
		cmd := exec.Command("make", "-f", "../../Makefile", "test", "EVERNET_TEST_JOBS="+jobs)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "EVERNET_TEST_JOBS must be a positive integer") {
			t.Errorf("jobs=%q: %v\n%s", jobs, err, out)
		}
	}
}

func TestMakefileVerifyS5(t *testing.T) {
	dir := t.TempDir()
	const fakeGo = "#!/bin/sh\nprintf '%s\\n' \"$GOWORK\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "go"), []byte(fakeGo), 0700); err != nil {
		t.Fatal(err)
	}
	inputs := []string{
		"VERIFY_S5_SERVER=/server checkout",
		"VERIFY_S5_IMAGE=sha256:abc",
		"VERIFY_S5_ENTRY=/entry",
		"VERIFY_S5_HELPER=/helper",
		"VERIFY_S5_PRODUCTION_HELPER=/production helper",
		"VERIFY_S5_EASYTIER=/bundle",
	}
	run := func(missing, filter string) ([]byte, error) {
		cmd := exec.Command("make", "--no-print-directory", "verify-s5", "VERIFY_S5_RUN="+filter)
		cmd.Dir = "../.."
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH")}
		for _, input := range inputs {
			if !strings.HasPrefix(input, missing+"=") {
				cmd.Env = append(cmd.Env, input)
			}
		}
		return cmd.CombinedOutput()
	}
	for _, input := range inputs {
		name, _, _ := strings.Cut(input, "=")
		out, err := run(name, "")
		if err == nil || !strings.Contains(string(out), name+" is required") || strings.Contains(string(out), "test\n") {
			t.Errorf("missing %s: %s (%v)", name, out, err)
		}
	}
	for _, tc := range []struct{ filter, want string }{
		{"", "^TestS5a$"},
		{"restart_.*|freeze", "^TestS5a$/^(restart_.*|freeze)$"},
		{"a'b|^logout_all$", "^TestS5a$/^(a'b|^logout_all$)$"},
	} {
		out, err := run("", tc.filter)
		want := strings.Join([]string{
			"off", "test", "-mod=readonly", "-count=1", "-timeout=25m", "./tools/verify-s5",
			"-run", tc.want, "-args", "-verify-s5",
			"-verify-s5-server", "/server checkout", "-verify-s5-image", "sha256:abc",
			"-verify-s5-entry", "/entry", "-verify-s5-helper", "/helper",
			"-verify-s5-production-helper", "/production helper", "-verify-s5-easytier", "/bundle",
		}, "\n") + "\n"
		if err != nil || string(out) != want {
			t.Errorf("filter %q: got %q (%v), want %q", tc.filter, out, err, want)
		}
	}
}

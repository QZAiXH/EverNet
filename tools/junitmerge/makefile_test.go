package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
		"go":                   "#!/bin/sh\nexit 0\n",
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
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FIXTURE", dir)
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

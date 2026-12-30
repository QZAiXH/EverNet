package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

type workflowStep struct {
	Name, ID, Uses, Run, If, Shell string
	With, Env                      map[string]string
}

type workflowJob struct {
	Timeout      int `yaml:"timeout-minutes"`
	Env, Outputs map[string]string
	If           string
	Needs        []string
	Runner       string `yaml:"runs-on"`
	Permissions  map[string]string
	Steps        []workflowStep
	Strategy     struct {
		Matrix struct {
			Include []struct{ Runner, Platform, Arch, Extension, Protoc, Digest, Suffix string }
		}
	}
}

func desktopWorkflow(t *testing.T) map[string]workflowJob {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/release-desktop.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w struct {
		On struct {
			Push     struct{ Tags []string }
			Dispatch struct {
				Inputs map[string]struct{ Type, Default string }
			} `yaml:"workflow_dispatch"`
		}
		Permissions map[string]string
		Jobs        map[string]workflowJob
	}
	if err := yaml.Unmarshal(data, &w); err != nil {
		t.Fatal(err)
	}
	if strings.Join(w.On.Push.Tags, ",") != "v*" || w.On.Dispatch.Inputs["version"].Type != "string" ||
		w.On.Dispatch.Inputs["prerelease"].Type != "boolean" || w.On.Dispatch.Inputs["publish"].Default != "false" {
		t.Fatal("expected version tags and opt-in manual publishing")
	}
	if len(w.Permissions) != 1 || w.Permissions["contents"] != "read" {
		t.Fatal("expected read-only default")
	}
	for name, job := range w.Jobs {
		for _, step := range job.Steps {
			if step.Run == "" || step.Shell == "pwsh" {
				continue
			}
			if output, err := exec.Command("bash", "-n", "-c", step.Run).CombinedOutput(); err != nil {
				t.Fatalf("%s shell syntax: %q", name, output)
			}
		}
		if name == "release" {
			if len(job.Permissions) != 1 || job.Permissions["contents"] != "write" {
				t.Fatal("release needs only contents write")
			}
		} else if job.Permissions != nil {
			t.Fatalf("unexpected override in %s", name)
		}
	}
	if regexp.MustCompile(`(?i)github_pat_|gh[pousr]_|BEGIN .*PRIVATE KEY|secrets\.|EverNet-server|(?:password|token|secret)\s*[:=]\s*[^\s$]`).Match(data) {
		t.Fatal("unexpected credential or server reference")
	}
	return w.Jobs
}

func TestDesktopWorkflow(t *testing.T) {
	jobs := desktopWorkflow(t)
	build := jobs["build"]
	rows := build.Strategy.Matrix.Include
	if build.Runner != "${{ matrix.runner }}" || len(rows) != 3 {
		t.Fatal("expected three native runners")
	}
	want := map[string]string{"linux": "ubuntu-latest/amd64/deb", "macos": "macos-latest/arm64/pkg", "windows": "windows-latest/amd64/exe"}
	for tool, version := range map[string]string{"go": "1.27.4", "node": "26.1.0", "python": "3.13.17"} {
		setup := action(t, build, "actions/setup-"+tool)
		if setup.With[tool+"-version"] != version {
			t.Errorf("expected %s %s", tool, version)
		}
	}
	if strings.Join(build.Needs, ",") != "version,easytier,helper" {
		t.Fatal("installer jobs must wait for both independent Rust producers")
	}
	for _, producer := range []string{"easytier", "helper"} {
		job := jobs[producer]
		if strings.Join(job.Needs, ",") != "version" || job.Timeout < 60 || job.Runner != build.Runner ||
			!reflect.DeepEqual(job.Strategy, build.Strategy) {
			t.Fatalf("expected a bounded independent native matrix for %s", producer)
		}
		upload := action(t, job, "actions/upload-artifact")
		download := step(t, build, producer)
		if upload.With["name"] != producer+"-${{ matrix.platform }}" || upload.With["name"] != download.With["name"] ||
			upload.With["if-no-files-found"] != "error" || upload.With["overwrite"] != "true" {
			t.Fatalf("missing same-run %s transfer", producer)
		}
		if !strings.HasPrefix(download.Uses, "actions/download-artifact@") ||
			download.With["repository"] != "" || download.With["run-id"] != "" ||
			download.With["pattern"] != "" {
			t.Fatalf("expected same-run named download for %s", producer)
		}
		if producer == "easytier" {
			if upload.With["path"] != "easytier/" || download.With["path"] != "easytier" {
				t.Fatal("EasyTier must download into the packager bundle directory")
			}
		} else if download.With["path"] != "" && download.With["path"] != "." {
			t.Fatal("Matrix helper must download to the workspace root")
		}
		for _, row := range rows {
			if job.Outputs[row.Platform] != "${{ steps.pin.outputs."+row.Platform+" }}" {
				t.Fatalf("missing independent %s digest for %s", producer, row.Platform)
			}
		}
	}
	linux := step(t, jobs["easytier"], "linux-deps")
	if linux.If != "matrix.platform == 'linux'" || !regexp.MustCompile(`(?m)apt-get install .*\bmold\b`).MatchString(activeScript(linux.Run)) {
		t.Fatal("Linux must install the mold linker required by EasyTier")
	}
	tools := activeScript(step(t, jobs["easytier"], "toolchains").Run)
	for _, command := range []string{
		"rustup toolchain install 1.96.0 --profile minimal --component rust-docs",
		"v29.3/protoc-29.3-${{ matrix.protoc }}.zip",
	} {
		if !strings.Contains(tools, command) {
			t.Errorf("missing toolchain command %s", command)
		}
	}
	windowsHelper := step(t, jobs["helper"], "windows-compile")
	if action(t, jobs["helper"], "actions/upload-artifact").With["path"] != "matrix-helper${{ matrix.suffix }}" ||
		build.Env["EVERNET_PACKAGE_MATRIX"] != "matrix-helper${{ matrix.suffix }}" {
		t.Fatal("helper artifact must retain native suffix")
	}
	if windowsHelper.Shell != "pwsh" ||
		!strings.Contains(windowsHelper.Run, "Launch-VsDevShell.ps1") || strings.Contains(windowsHelper.Run, "GITHUB_ENV") {
		t.Fatal("compile the Windows .exe in the native developer shell")
	}
	if build.Env["EVERNET_PACKAGE_MATRIX_SHA256"] != "${{ needs.helper.outputs[matrix.platform] }}" ||
		build.Env["EASYTIER_SHA256"] != "${{ needs.easytier.outputs[matrix.platform] }}" {
		t.Fatal("expected pinned production helper and independent producer checksums")
	}
	packaging := step(t, build, "package")
	if packaging.If != "matrix.platform != 'windows'" {
		t.Fatal("expected Unix packaging on Linux and macOS")
	}
	windows := step(t, build, "windows-package")
	if windows.Shell != "pwsh" || windows.If != "matrix.platform == 'windows'" {
		t.Fatal("expected native Windows packaging")
	}
	script := activeScript(step(t, jobs["easytier"], "windows-tools").Run)
	for _, prerequisite := range []string{"Launch-VsDevShell.ps1", "LIBCLANG_PATH", "PROTOC_INCLUDE", "libprotoc 29.3", "Get-FileHash", "${{ matrix.digest }}"} {
		if !strings.Contains(script, prerequisite) {
			t.Errorf("missing Windows prerequisite %s", prerequisite)
		}
	}
	if !strings.Contains(windows.Run, "Launch-VsDevShell.ps1") ||
		!strings.Contains(windows.Run, "ISCC.exe") ||
		!strings.Contains(windows.Run, `python tools/packaging/windows.py --version "$env:VERSION" --output-dir dist --easytier-dir easytier --easytier-sha256 "$env:EASYTIER_SHA256"`) ||
		strings.Contains(windows.Run, "--config") {
		t.Fatal("expected Windows production source build with no preset")
	}
	for _, row := range rows {
		if row.Runner+"/"+row.Arch+"/"+row.Extension != want[row.Platform] {
			t.Fatalf("unexpected platform %+v", row)
		}
		delete(want, row.Platform)
		if _, err := os.Stat(row.Platform + ".py"); err != nil {
			t.Fatal(err)
		}
		if row.Platform == "windows" {
			if row.Suffix != ".exe" || row.Protoc != "win64" || row.Digest != "57ea59e9f551ad8d71ffaa9b5cfbe0ca1f4e720972a1db7ec2d12ab44bff9383" {
				t.Fatal("expected pinned protoc 29.3 win64")
			}
			continue
		}
		t.Run(row.Platform, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "python3"), `#!/bin/bash
printf '%s\n' "$@" >> args
`)
			script := strings.ReplaceAll(packaging.Run, "${{ matrix.platform }}", row.Platform)
			if err := runStep(t, dir, script, "PATH="+dir, "VERSION=2.4.6", "EASYTIER_SHA256=pin"); err != nil {
				t.Fatal(err)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			wantArgs := "tools/packaging/" + row.Platform + ".py\n--version\n2.4.6\n--output-dir\ndist\n--easytier-dir\neasytier\n--easytier-sha256\npin\n"
			if string(args) != wantArgs {
				t.Errorf("packager arguments %q, want %q", args, wantArgs)
			}
		})
	}
}

func TestDesktopWorkflowProducers(t *testing.T) {
	jobs := desktopWorkflow(t)
	var unix workflowStep
	for _, candidate := range jobs["easytier"].Steps {
		if candidate.Name == "Build Unix EasyTier" {
			unix = candidate
		}
	}
	windows := step(t, jobs["easytier"], "windows-tools")
	const easytier = "python -u core/go/easytier-dist/build.py easytier --target-dir .cargo-target"
	if unix.If != "matrix.platform != 'windows'" || windows.If != "matrix.platform == 'windows'" ||
		windows.Shell != "pwsh" || !strings.HasSuffix(strings.TrimSpace(activeScript(windows.Run)), "\n"+easytier) {
		t.Fatal("expected native EasyTier builds on Unix and Windows")
	}
	compile := step(t, jobs["helper"], "compile")
	windowsCompile := step(t, jobs["helper"], "windows-compile")
	const cargo = "+1.100.1 build --release --locked --no-default-features -p evernet-matrix-helper --manifest-path core/rust/Cargo.toml --target-dir .cargo-target"
	if compile.If != "matrix.platform != 'windows'" || windowsCompile.If != "matrix.platform == 'windows'" ||
		!strings.Contains(activeScript(windowsCompile.Run), "cargo "+cargo+"\n") ||
		!strings.Contains(activeScript(windowsCompile.Run), `Copy-Item .cargo-target\release\evernet-matrix-helper.exe matrix-helper.exe`) {
		t.Fatal("expected production helper command and Windows executable transfer")
	}

	dir := t.TempDir()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	// Substitute only native compilation. Execute the workflow's actual pin scripts.
	write(t, filepath.Join(dir, "protoc"), `#!/bin/bash
[[ "$*" == --version ]] || exit 1
echo "libprotoc $PROTOC_VERSION"
`)
	write(t, filepath.Join(dir, "python"), `#!/bin/bash
set -eu
if [[ "$1" == -c ]]; then exec python3 "$@"; fi
[[ "python $*" == "`+easytier+`" ]]
mkdir -p easytier/licenses
printf abc > easytier/easytier-core
printf notice > easytier/licenses/.hidden
`)
	write(t, filepath.Join(dir, "cargo"), `#!/bin/bash
set -eu
[[ "$*" == "`+cargo+`" ]]
mkdir -p .cargo-target/release
printf abc > .cargo-target/release/evernet-matrix-helper
`)
	path := "PATH=" + dir + ":" + os.Getenv("PATH")
	if runStep(t, dir, unix.Run, path, "PROTOC_VERSION=28.0") == nil {
		t.Fatal("accepted wrong protoc")
	}
	if _, err := os.Stat(filepath.Join(dir, "easytier")); !os.IsNotExist(err) {
		t.Fatal("started EasyTier before checking protoc")
	}
	if err := runStep(t, dir, unix.Run, path, "PROTOC_VERSION=29.3"); err != nil {
		t.Fatal(err)
	}
	if err := runStep(t, dir, compile.Run, path); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "matrix-helper.exe"), "windows")
	for producer, digest := range map[string]string{
		"easytier": "07c05779ecca4d3b8fe0eb8904764c42b8eff55bc96fd10f9a3fbcc1be62509a",
		"helper":   "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad",
	} {
		for _, row := range jobs[producer].Strategy.Matrix.Include {
			output := filepath.Join(dir, producer+"-"+row.Platform)
			script := strings.NewReplacer("${{ matrix.platform }}", row.Platform, "${{ matrix.suffix }}", row.Suffix).Replace(step(t, jobs[producer], "pin").Run)
			if err := runStep(t, dir, script, path, "PYTHONPATH="+root, "PYTHONDONTWRITEBYTECODE=1", "GITHUB_OUTPUT="+output); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output)
			expected := digest
			if producer == "helper" && row.Platform == "windows" {
				expected = "340d600392818df2413382dc7d8325c360d83ea49a262d31760348484bbc10b5"
			}
			if err != nil || string(data) != row.Platform+"="+expected+"\n" {
				t.Fatalf("%s pin: %q %v", producer, data, err)
			}
		}
	}
}

func TestDesktopWorkflowCache(t *testing.T) {
	jobs := desktopWorkflow(t)
	if action(t, jobs["easytier"], "actions/upload-artifact").With["include-hidden-files"] != "true" {
		t.Fatal("EasyTier licenses include hidden directories")
	}
	for job, input := range map[string]string{"easytier": "core/go/easytier-dist/**", "helper": "core/rust/**"} {
		t.Run(job, func(t *testing.T) {
			cache := action(t, jobs[job], "actions/cache")
			for _, value := range []string{job, "${{ runner.os }}", "${{ runner.arch }}", "steps.image.outputs.version", "hashFiles('" + input + "', '.github/workflows/release-desktop.yml')"} {
				if !strings.Contains(cache.With["key"], value) {
					t.Errorf("missing cache scope %s", value)
				}
			}
			if cache.With["path"] != ".cargo-target" || cache.With["restore-keys"] != "" {
				t.Fatal("expected isolated exact Rust target cache")
			}
			reset := step(t, jobs[job], "cold")
			if reset.If != "steps.cache.outputs.cache-hit != 'true'" {
				t.Fatal("partial cache restores must be discarded")
			}
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, ".cargo-target"), 0755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(dir, ".cargo-target", "stale"), "invalid")
			write(t, filepath.Join(dir, "keep"), "input")
			if err := runStep(t, dir, reset.Run); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, ".cargo-target", "stale")); !os.IsNotExist(err) {
				t.Fatal("retained partial Cargo target")
			}
			if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func action(t *testing.T, job workflowJob, name string) workflowStep {
	t.Helper()
	for _, s := range job.Steps {
		if strings.HasPrefix(s.Uses, name+"@") {
			return s
		}
	}
	t.Fatalf("missing action %s", name)
	return workflowStep{}
}

func runStep(t *testing.T, dir, script string, env ...string) error {
	t.Helper()
	cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("workflow step: %q", output)
	}
	return err
}

func TestDesktopWorkflowVersion(t *testing.T) {
	script := step(t, desktopWorkflow(t)["version"], "resolve").Run
	for _, tc := range []struct{ ref, version, want string }{
		{"refs/tags/v1.2.3", "", "1.2.3"},
		{"refs/heads/main", "v2.3.4", "2.3.4"},
		{"refs/heads/main", "", "0.0.42"},
		{"refs/tags/v1.2.3-rc.1", "", "1.2.3"},
		{"refs/heads/main", "1.2.3\nbad=1", ""},
		{"refs/tags/v../bad", "", ""},
		{"refs/tags/v1.0.0", "2.0.0", ""},
	} {
		dir := t.TempDir()
		out := filepath.Join(dir, "output")
		err := runStep(t, dir, script, "GITHUB_OUTPUT="+out, "GITHUB_REF="+tc.ref, "REQUESTED="+tc.version, "GITHUB_RUN_NUMBER=42")
		data, readErr := os.ReadFile(out)
		if readErr != nil && !(tc.want == "" && os.IsNotExist(readErr)) {
			t.Fatal(readErr)
		}
		if tc.want == "" {
			if err == nil || len(data) > 0 {
				t.Errorf("accepted %+v", tc)
			}
		} else if err != nil || !strings.Contains(string(data), "version="+tc.want+"\n") {
			t.Errorf("%+v got %q", tc, data)
		}
	}
}

func step(t *testing.T, job workflowJob, id string) workflowStep {
	t.Helper()
	for _, s := range job.Steps {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("missing step %s", id)
	return workflowStep{}
}

func activeScript(script string) string {
	var active []string
	for line := range strings.Lines(script) {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			active = append(active, line)
		}
	}
	return strings.Join(active, "")
}

func TestDesktopWorkflowArtifacts(t *testing.T) {
	jobs := desktopWorkflow(t)
	inspect := step(t, jobs["build"], "inspect")
	if inspect.If != "matrix.platform == 'macos'" {
		t.Fatal("expected macOS payload inspection")
	}
	inspection := activeScript(inspect.Run)
	for _, name := range []string{
		`pkgutil --expand-full "dist/EverNet-$VERSION-macos-arm64.pkg"`, "Payload", "EverNet.app",
		"evernet-matrix-helper", "evernet-tun-helper", "LaunchDaemons", "-request", "postinstall",
		`lipo "$contents/MacOS/$binary" -verify_arch arm64`,
	} {
		if !strings.Contains(inspection, name) {
			t.Errorf("missing package check for %s", name)
		}
	}
	for _, name := range []string{"build", "bundle"} {
		upload := action(t, jobs[name], "actions/upload-artifact")
		if upload.With["overwrite"] != "true" || upload.With["if-no-files-found"] != "error" {
			t.Fatalf("expected retryable artifact upload for %s", name)
		}
	}
	installer := action(t, jobs["build"], "actions/upload-artifact").With
	const file = "dist/EverNet-${{ env.VERSION }}-${{ matrix.platform }}-${{ matrix.arch }}.${{ matrix.extension }}"
	if installer["name"] != "installer-${{ matrix.platform }}-${{ matrix.arch }}" ||
		strings.TrimSpace(installer["path"]) != file+"\n"+file+".sha256" {
		t.Fatal("artifact path must match the native packager output")
	}
	bundle := jobs["bundle"]
	combined := action(t, bundle, "actions/upload-artifact").With
	if combined["name"] != "desktop" || combined["path"] != "dist/" || strings.Join(bundle.Needs, ",") != "version,build" {
		t.Fatal("expected a combined desktop artifact after all three installers")
	}
	download := step(t, bundle, "download")
	if !strings.HasPrefix(download.Uses, "actions/download-artifact@") || download.With["pattern"] != "installer-*" || download.With["merge-multiple"] != "true" || download.With["path"] != "dist" {
		t.Fatal("missing installer fan-in")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "dist"), 0755); err != nil {
		t.Fatal(err)
	}
	const deb = "EverNet-1.2.3-linux-amd64.deb"
	const pkg = "EverNet-1.2.3-macos-arm64.pkg"
	const exe = "EverNet-1.2.3-windows-amd64.exe"
	const hash = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad  "
	for _, name := range []string{deb, pkg, exe} {
		write(t, filepath.Join(dir, "dist", name+".sha256"), hash+name+"\n")
		write(t, filepath.Join(dir, "dist", name), "abc")
	}
	if err := runStep(t, dir, step(t, bundle, "checksums").Run, "VERSION=1.2.3"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "dist", "SHA256SUMS"))
	if err != nil || string(data) != hash+deb+"\n"+hash+pkg+"\n"+hash+exe+"\n" {
		t.Fatalf("manifest %q %v", data, err)
	}
	write(t, filepath.Join(dir, "dist", exe), "tampered")
	if runStep(t, dir, step(t, bundle, "checksums").Run, "VERSION=1.2.3") == nil {
		t.Fatal("accepted an installer that disagrees with its native checksum")
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopWorkflowRelease(t *testing.T) {
	jobs := desktopWorkflow(t)
	release := jobs["release"]
	if release.If != "github.event_name == 'push' || inputs.publish" || strings.Join(release.Needs, ",") != "version,bundle" {
		t.Fatal("release must follow artifact upload on tag push or explicit publish")
	}
	download := step(t, release, "download")
	if download.With["name"] != "desktop" || !strings.HasPrefix(download.Uses, "actions/download-artifact@") {
		t.Fatal("missing release bundle")
	}
	publish := step(t, release, "publish")
	if publish.Env["GH_TOKEN"] != "${{ github.token }}" || publish.Env["GH_REPO"] != "${{ github.repository }}" {
		t.Fatal("expected repository-scoped publishing")
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, "gh"), `#!/bin/bash
set -eu
echo "$*" >> log
case "$1 $2" in
    "api repos/owner/EverNet/git/matching-refs/tags/v1.2.3")
        echo refs/tags/v1.2.30
        if [[ -n "$REVISION" ]]; then echo refs/tags/v1.2.3; fi ;;
    "api repos/owner/EverNet/commits/refs/tags/v1.2.3") echo "$REVISION" ;;
    "api repos/owner/EverNet/releases?per_page=100")
        [[ "$3" == --paginate && "$4" == --jq && "$5" == '.[].tag_name' ]]
        echo v1.2.30
        if [[ "$LOOKUP_STATUS" != 0 ]]; then exit "$LOOKUP_STATUS"; fi
        if [[ -f draft ]]; then echo v1.2.3; fi ;;
    "release create") test ! -f draft && touch draft ;;
    "release upload")
        [[ "$*" == 'release upload v1.2.3 EverNet-1.2.3-linux-amd64.deb EverNet-1.2.3-macos-arm64.pkg EverNet-1.2.3-windows-amd64.exe EverNet-1.2.3-windows-amd64.exe.sha256 SHA256SUMS --clobber' ]]
        if [[ ! -f interrupted ]]; then touch interrupted; exit 1; fi ;;
    "release edit") touch published ;;
    *) exit 2 ;;
esac
`)
	write(t, filepath.Join(dir, "EverNet-1.2.3-linux-amd64.deb"), "linux")
	write(t, filepath.Join(dir, "EverNet-1.2.3-macos-arm64.pkg"), "mac")
	write(t, filepath.Join(dir, "EverNet-1.2.3-windows-amd64.exe"), "windows")
	if err := runStep(t, dir, "shasum -a 256 EverNet-* > SHA256SUMS\nshasum -a 256 *.exe > EverNet-1.2.3-windows-amd64.exe.sha256"); err != nil {
		t.Fatal(err)
	}
	run := func(revision string, lookupStatus int) error {
		return runStep(t, dir, publish.Run,
			"PATH="+dir+":"+os.Getenv("PATH"), "GH_REPO=owner/EverNet",
			"GITHUB_SHA=123", "REVISION="+revision, "LOOKUP_STATUS="+strconv.Itoa(lookupStatus),
			"TAG=v1.2.3", "PRERELEASE=true", "VERSION=1.2.3")
	}
	if run("456", 0) == nil {
		t.Fatal("accepted a conflicting tag")
	}
	if _, err := os.Stat(filepath.Join(dir, "draft")); !os.IsNotExist(err) {
		t.Fatal("modified conflicting release")
	}
	for _, status := range []int{1, 4} {
		err := run("123", status)
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != status {
			t.Fatalf("expected release lookup failure %d to propagate, got %v", status, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "draft")); !os.IsNotExist(err) {
			t.Fatal("created a draft on failed release lookup")
		}
	}
	if run("", 0) == nil {
		t.Fatal("ignored upload failure")
	}
	if _, err := os.Stat(filepath.Join(dir, "published")); !os.IsNotExist(err) {
		t.Fatal("published incomplete draft")
	}
	if err := run("123", 0); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(log)
	if strings.Count(calls, "release create") != 1 || !strings.Contains(calls, "--draft --target 123") ||
		strings.Count(calls, "release upload") != 2 || !strings.Contains(calls, "release edit v1.2.3 --draft=false --prerelease=true") {
		t.Fatalf("retry: %q", calls)
	}
	for _, pattern := range []string{"refs/tags/v1.2.3", "v1.2.3"} {
		t.Run("grep_error_"+pattern, func(t *testing.T) {
			t.Setenv("FAIL_PATTERN", pattern)
			write(t, filepath.Join(dir, "grep"), `#!/bin/bash
for arg in "$@"; do
    if [[ "$arg" == "$FAIL_PATTERN" ]]; then exit 2; fi
done
exec /usr/bin/grep "$@"
`)
			write(t, filepath.Join(dir, "log"), "")
			err := run("123", 0)
			log, readErr := os.ReadFile(filepath.Join(dir, "log"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if err == nil || strings.Contains(string(log), "release ") {
				t.Fatalf("expected lookup error before release mutation, got %v, calls %q", err, log)
			}
		})
	}
}

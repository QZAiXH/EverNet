package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestRustSubprocessOutputIsolation(t *testing.T) {
	for _, location := range inheritedRustOutput(t, "../../core/rust") {
		t.Errorf("%s: self-invoking test inherits runner output via .status(), capture it with .output()", location)
	}
}

func TestRustSubprocessGuard(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		unsafe       bool
	}{
		{"converted executable", `let exe = std::env::current_exe().unwrap();
			Command::new(exe.to_str().unwrap()).status();`, true},
		{"converted bound command", `let exe = current_exe()?;
			let mut child = Command::new(exe.as_path()
				.to_str().expect("UTF-8 executable"));
			child.arg("--exact").status();`, true},
		{"converted captured", `let exe = current_exe().unwrap();
			Command::new(exe.to_str().unwrap()).output().unwrap();`, false},
		{"converted sibling", `let exe = current_exe().unwrap();
			Command::new(exe.with_file_name("helper").to_str().unwrap()).status();`, false},
		{"local executable", `let exe = std::env::current_exe().unwrap();
			Command::new(exe).arg("--exact").arg("child").status().unwrap();`, true},
		{"borrowed executable and bound command", `let path: PathBuf = env::current_exe()?;
			let mut child = std::process::Command::new(&path);
			child.arg("--exact")
				.status().unwrap();`, true},
		{"local launcher", `let launcher = "dbus-run-session";
			Command::new(launcher).status();`, true},
		{"captured local executable", `let exe = current_exe().unwrap();
			Command::new(&exe).output().unwrap();
			Command::new("other").arg(exe).status();`, false},
		{"sibling program", `let helper = current_exe().unwrap().with_file_name("helper");
			Command::new(helper).status();`, false},
		{"restored executable", `let exe = current_exe().expect("test binary");
			{ let exe = "other"; Command::new(exe).output(); }
			Command::new(exe.as_path()).status();`, true},
		{"shadowed executable", `let exe = current_exe().unwrap();
			{ let exe = "other"; Command::new(exe).status(); }`, false},
		{"reassigned executable", `let mut exe = current_exe().unwrap();
			exe = other_path();
			Command::new(exe).status();`, false},
		{"self", `std::process::Command::new(env::current_exe().unwrap()).status().unwrap();`, true},
		{"bound self", `let mut child = Command::new(std::env::current_exe().unwrap());
			child.arg("--exact").arg("child").status().unwrap();`, true},
		{"bound dbus", `let mut bus = std::process::Command::new("dbus-run-session");
			bus.arg("--");
			let status = bus.status().unwrap();`, true},
		{"bound captured", `let mut child = Command::new(current_exe().unwrap());
			child.output().unwrap();
			response.status();`, false},
		{"shadowed", `let mut child = Command::new(current_exe().unwrap());
			let mut child = Command::new("other");
			child.status();`, false},
		{"separate blocks", `{ let mut child = Command::new(current_exe().unwrap()); }
			fn check(child: Response) { child.status(); }`, false},
		{"dbus", `Command::new("dbus-run-session")
			.arg("--")
			.args(["--exact", "child"])
			.status()
			.expect("child");`, true},
		{"captured", `let output = Command::new("dbus-run-session")
			.arg(std::env::current_exe().unwrap())
			.output().unwrap();
			assert!(output.status.success());
			response.status();`, false},
		{"unrelated", `// Command::new(current_exe().unwrap()).status();
			Command::new("other").status();`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "crate", "src")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "lib.rs")
			if err := os.WriteFile(path, []byte("#[test]\nfn child() {\n"+tc.source+"\n}"), 0600); err != nil {
				t.Fatal(err)
			}
			got := inheritedRustOutput(t, root)
			if (len(got) > 0) != tc.unsafe {
				t.Fatalf("unsafe = %v, findings = %v", tc.unsafe, got)
			}
		})
	}
}

// Keep line numbers intact when masking comments and strings.
var (
	rustLiteral    = regexp.MustCompile(`(?s)//[^\n]*|/\*.*?\*/|"(?:\\.|[^"\\])*"`)
	rustStatus     = regexp.MustCompile(`\bCommand\s*::\s*new\s*\([^;]*?\.\s*status\s*\(\s*\)`)
	rustSelf       = regexp.MustCompile(`\bcurrent_exe\s*\(|"dbus-run-session"`)
	rustStatement  = regexp.MustCompile(`[^;{}]+|[{}]`)
	rustBinding    = regexp.MustCompile(`(?s)^\s*(?:let\s+(?:mut\s+)?)?(\w+)\s*(?::[^=]+)?=\s*([^=].*)`)
	rustCommand    = regexp.MustCompile(`^(?:::)?(?:std\s*::\s*process\s*::\s*)?Command\s*::\s*new\s*\(`)
	rustExecutable = regexp.MustCompile(`^&?\s*(?:"dbus-run-session"|(?:std\s*::\s*)?(?:env\s*::\s*)?current_exe\s*\(\s*\)\s*` +
		`(?:\?|\.\s*(?:unwrap|expect)\s*\([^()]*\)))\s*$`)
	// Follow conversions that preserve the executable, excluding path edits like with_file_name.
	rustProgram = regexp.MustCompile(`^\s*&?\s*(\w+)\s*(?:\.\s*(?:as_path|as_os_str|clone)\s*\(\s*\)\s*)*` +
		`(?:\.\s*to_str\s*\(\s*\)\s*(?:\?|\.\s*(?:unwrap|expect)\s*\([^()]*\))\s*)?\)`)
	rustLaunch      = regexp.MustCompile(`\.\s*(?:output|spawn|status)\s*\(`)
	rustBoundStatus = regexp.MustCompile(`\b(\w+)\s*(?:\.\s*\w+\s*\((?:[^()]|\([^()]*\))*\)\s*)*\.\s*status\s*\(\s*\)`)
)

type rustLocal int

const (
	executablePath rustLocal = iota + 1
	selfCommand
)

func usesRustExecutable(command []byte, locals map[string]rustLocal) bool {
	constructor := rustCommand.FindIndex(command)
	if constructor == nil {
		return false
	}
	program := rustProgram.FindSubmatch(command[constructor[1]:])
	return program != nil && locals[string(program[1])] == executablePath
}

// Follow local paths and Commands until reassignment or block exit.
// A launch returns a result, so its binding is no longer a Command.
func boundRustStatuses(code []byte) []int {
	var offsets []int
	locals := make(map[string]rustLocal)
	var scopes []map[string]rustLocal
	for _, span := range rustStatement.FindAllIndex(code, -1) {
		stmt := code[span[0]:span[1]]
		switch string(stmt) {
		case "{":
			scopes = append(scopes, locals)
			locals = maps.Clone(locals)
		case "}":
			if len(scopes) > 0 {
				locals = scopes[len(scopes)-1]
				scopes = scopes[:len(scopes)-1]
			}
		default:
			for _, match := range rustStatus.FindAllIndex(stmt, -1) {
				command := stmt[match[0]:match[1]]
				if !rustSelf.Match(command) && usesRustExecutable(command, locals) {
					offsets = append(offsets, span[0]+match[0])
				}
			}
			for _, call := range rustBoundStatus.FindAllSubmatchIndex(stmt, -1) {
				if locals[string(stmt[call[2]:call[3]])] == selfCommand {
					offsets = append(offsets, span[0]+call[0])
				}
			}
			if binding := rustBinding.FindSubmatch(stmt); binding != nil {
				name, value := string(binding[1]), binding[2]
				switch {
				case rustExecutable.Match(value):
					locals[name] = executablePath
				case rustCommand.Match(value) && !rustLaunch.Match(value) &&
					(rustSelf.Match(value) || usesRustExecutable(value, locals)):
					locals[name] = selfCommand
				default:
					delete(locals, name)
				}
			}
		}
	}
	return offsets
}

func inheritedRustOutput(t *testing.T, root string) []string {
	t.Helper()
	var findings []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == "target" {
			return filepath.SkipDir
		}
		if entry.IsDir() || filepath.Ext(path) != ".rs" {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !rustSelf.Match(source) {
			return nil
		}
		code := rustLiteral.ReplaceAllFunc(source, func(literal []byte) []byte {
			if string(literal) == `"dbus-run-session"` {
				return literal
			}
			return append([]byte(" "), bytes.Repeat([]byte("\n"), bytes.Count(literal, []byte("\n")))...)
		})
		offsets := boundRustStatuses(code)
		for _, match := range rustStatus.FindAllIndex(code, -1) {
			if rustSelf.Match(code[match[0]:match[1]]) {
				offsets = append(offsets, match[0])
			}
		}
		for _, offset := range offsets {
			line := 1 + bytes.Count(code[:offset], []byte("\n"))
			findings = append(findings, fmt.Sprintf("%s:%d", path, line))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

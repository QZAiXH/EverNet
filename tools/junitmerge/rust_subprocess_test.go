package main

import (
	"bytes"
	"fmt"
	"io/fs"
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
		{"self", `std::process::Command::new(env::current_exe().unwrap()).status().unwrap();`, true},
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

// Check direct Command builder chains, including inline unit tests and shared
// test support. Keep line numbers intact when masking comments and strings.
var (
	rustLiteral = regexp.MustCompile(`(?s)//[^\n]*|/\*.*?\*/|"(?:\\.|[^"\\])*"`)
	rustStatus  = regexp.MustCompile(`\bCommand\s*::\s*new\s*\([^;]*?\.\s*status\s*\(\s*\)`)
	rustSelf    = regexp.MustCompile(`\bcurrent_exe\s*\(|"dbus-run-session"`)
)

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
		for _, match := range rustStatus.FindAllIndex(code, -1) {
			if rustSelf.Match(code[match[0]:match[1]]) {
				line := 1 + bytes.Count(code[:match[0]], []byte("\n"))
				findings = append(findings, fmt.Sprintf("%s:%d", path, line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

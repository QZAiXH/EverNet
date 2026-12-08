package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeStrictJUnitCounts(t *testing.T) {
	const goJSON = `{"Action":"start","Package":"example.org/go"}
{"Action":"pass","Package":"example.org/go","Test":"TestParent/child","Elapsed":0.125}
{"Action":"pass","Package":"example.org/go","Test":"TestParent"}
{"Action":"skip","Package":"example.org/go","Test":"TestSkip"}
{"Action":"output","Package":"example.org/go","Test":"TestFail","Output":"assertion failed\n"}
{"Action":"fail","Package":"example.org/go","Test":"TestFail"}
{"Action":"fail","Package":"example.org/go"}
{"Action":"build-output","ImportPath":"example.org/broken [example.org/broken.test]","Output":"undefined: missing\n"}
{"Action":"build-fail","ImportPath":"example.org/broken [example.org/broken.test]"}
{"Action":"fail","Package":"example.org/broken","FailedBuild":"example.org/broken [example.org/broken.test]"}
`
	const moreGo = `{"Action":"pass","Package":"example.org/go","Test":"TestOther"}
{"Action":"pass","Package":"example.org/go"}`
	const cargo = `     Running unittests src/lib.rs (/tmp/target/debug/deps/first-123)

running 2 tests
test repeated ... ok
test unused ... ignored, requires the network

test result: ok. 1 passed; 0 failed; 1 ignored; 0 measured; 0 filtered out; finished in 0.01s

     Running tests/smoke.rs (/tmp/target/debug/deps/second-456)

running 1 test
test repeated ... FAILED

failures:

---- repeated stdout ----
assertion failed in Rust
Running workers...
Running tests/not-a-binary.rs (/printed/by/the/test)
Doc-tests from_stdout
error: retained in the failure body
error: test failed, to rerun pass --lib
test result: worker state
test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out
failures:
    repeated

test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out
Running foo (bar)
test phantom ... ok
---- unrelated stdout ----
remainder of failure detail

failures:
    repeated

test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.00s
error: test failed, to rerun pass --test smoke
error: 1 target failed:
    ` + "`--test smoke`" + `
`
	const vitest = `<testsuites tests="4" failures="1" errors="1" skipped="1"><testsuite name="ui" tests="4" failures="1"><testsuite name="file">
<testcase classname="src/app.test.ts" file="src/app.test.ts" name="renders" time="0.05"/>
<testcase classname="src/app.test.ts" name="sends"><failure message="assertion">expected request</failure></testcase>
<testcase classname="src/app.test.ts" name="handles interruption"><error message="interrupted"/></testcase>
<testcase classname="src/app.test.ts" name="loads later"><skipped/></testcase>
</testsuite></testsuite></testsuites>`

	result, err := merge([]input{
		{kind: inputGo, name: "first.json", contents: strings.NewReader(goJSON)},
		{kind: inputGo, name: "second.json", contents: strings.NewReader(moreGo)},
		{kind: inputRust, name: "cargo.log", contents: strings.NewReader(cargo)},
		{kind: inputJUnit, name: "vitest.xml", contents: strings.NewReader(vitest)},
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := result.payload
	if !result.failed {
		t.Fatal("merged result must report failures and errors")
	}
	var report struct {
		Suites []struct {
			Name     string `xml:"name,attr"`
			Tests    string `xml:"tests,attr"`
			Failures string `xml:"failures,attr"`
			Errors   string `xml:"errors,attr"`
			Skipped  string `xml:"skipped,attr"`
			Cases    []struct {
				ClassName string `xml:"classname,attr"`
				Name      string `xml:"name,attr"`
				File      string `xml:"file,attr"`
			} `xml:"testcase"`
		} `xml:"testsuite"`
	}
	if err := xml.Unmarshal(doc, &report); err != nil {
		t.Fatal(err)
	}
	want := map[string][4]string{
		"example.org/go": {"5", "1", "0", "1"}, "example.org/broken": {"1", "0", "1", "0"},
		"rust/first-123": {"2", "0", "0", "1"}, "rust/second-456": {"1", "1", "0", "0"},
		"file": {"4", "1", "1", "1"},
	}
	if len(report.Suites) != len(want) {
		t.Fatalf("unexpected suites: %s", doc)
	}
	seen := make(map[string]bool)
	for _, suite := range report.Suites {
		counts := [4]string{suite.Tests, suite.Failures, suite.Errors, suite.Skipped}
		if counts != want[suite.Name] {
			t.Fatalf("%s: got counts %v, want %v", suite.Name, counts, want[suite.Name])
		}
		for _, test := range suite.Cases {
			id := test.ClassName + "::" + test.Name
			if test.ClassName == "" || test.Name == "" || seen[id] {
				t.Fatalf("invalid or repeated test ID %q", id)
			}
			seen[id] = true
			if strings.HasPrefix(test.ClassName, "example.org/") && test.File != "" {
				t.Fatalf("Go test %s has file=%q", id, test.File)
			}
		}
	}
	for _, fragment := range []string{
		`name="TestParent/child" time="0.125"`, "undefined: missing", "expected request",
		"assertion failed in Rust", "Running workers...", "Running tests/not-a-binary.rs", "Doc-tests from_stdout",
		"retained in the failure body", "error: test failed, to rerun pass --lib", "test result: worker state",
		"test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out",
		"failures:&#xA;    repeated&#xA;&#xA;test result: ok. 1 passed;",
		"Running foo (bar)", "test phantom ... ok", "---- unrelated stdout ----", "remainder of failure detail",
	} {
		if !bytes.Contains(doc, []byte(fragment)) {
			t.Errorf("report missing %q", fragment)
		}
	}

	for _, tt := range []struct {
		name, data, want string
	}{
		{"duplicate", `<testsuite><testcase classname="example.org/go" name="TestParent"/></testsuite>`, "duplicate test ID"},
		{"empty suite", `<testsuites tests="0"><testsuite name="empty" tests="0"/></testsuites>`, "zero testcases"},
		{"root test count", `<testsuites tests="5"><testsuite><testcase classname="a" name="b"/></testsuite></testsuites>`, `declares tests="5"`},
		{"nested failure count", `<testsuites><testsuite failures="1"><testcase classname="a" name="b"/></testsuite></testsuites>`, `declares failures="1"`},
		{"root error count", `<testsuite errors="0"><testcase classname="a" name="b"><error/></testcase></testsuite>`, `declares errors="0"`},
		{"nested skip count", `<testsuite><testsuite skipped="0"><testcase classname="a" name="b"><skipped/></testcase></testsuite></testsuite>`, `declares skipped="0"`},
		{"empty sibling suite", `<testsuites><testsuite name="empty" tests="0"/><testsuite tests="1"><testcase classname="a" name="b"/></testsuite></testsuites>`, `suite "empty" contains zero testcases`},
		{"empty nested sibling suite", `<testsuite tests="1"><testsuite name="empty" tests="0"/><testsuite tests="1"><testcase classname="a" name="b"/></testsuite></testsuite>`, `suite "empty" contains zero testcases`},
		{"invalid count", `<testsuite skipped=""><testcase classname="a" name="b"/></testsuite>`, `declares skipped=""`},
		{"doctype", `<!DOCTYPE testsuite><testsuite/>`, "DOCTYPE"},
		{"ambiguous", `<testsuite><testcase classname="a" name="b"><failure/><error/></testcase></testsuite>`, "multiple results"},
		{"failure and skip", `<testsuite><testcase classname="a" name="b"><failure/><skipped/></testcase></testsuite>`, "multiple results"},
		{"trailing XML", `<testsuite/> <testsuite/>`, "trailing"},
		{"size limit", "", "32 MiB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var data io.Reader = strings.NewReader(tt.data)
			if tt.name == "size limit" {
				data = strings.NewReader(strings.Repeat(" ", 32*1024*1024+1))
			}
			_, err := merge([]input{
				{kind: inputGo, name: "go.json", contents: strings.NewReader(goJSON)},
				{kind: inputJUnit, name: "input.xml", contents: data},
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestReportInterruptedGoRun(t *testing.T) {
	const log = `{"Action":"start","Package":"example.org/complete"}
{"Action":"pass","Package":"example.org/complete","Test":"TestPassed"}
{"Action":"pass","Package":"example.org/complete"}
{"Action":"start","Package":"example.org/interrupted"}
{"Action":"pass","Package":"example.org/interrupted","Test":"TestEarlier"}
{"Action":"run","Package":"example.org/interrupted","Test":"TestInProgress"}
{"Action":"output","Package":"example.org/interrupted","Test":"TestInProgress","Output":"last test log\n"}
go: runner interrupted
`
	dir := t.TempDir()
	path := filepath.Join(dir, "go.json")
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"offline", []string{"-go", path}},
		{"managed", []string{"-runner", "go=1=go/root=" + path}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := filepath.Join(dir, tt.name+".xml")
			if err := run(append([]string{"-check", "-out", report}, tt.args...)); !errors.Is(err, errTestFailures) {
				t.Fatalf("expected interrupted run to be reported, got %v", err)
			}
			payload, err := os.ReadFile(report)
			if err != nil {
				t.Fatal(err)
			}
			for _, fragment := range []string{`name="TestPassed"`, `name="TestEarlier"`, `classname="example.org/interrupted" name="[runner error]"`, `last test log`, `go: runner interrupted`} {
				if !bytes.Contains(payload, []byte(fragment)) {
					t.Errorf("missing %q in %s", fragment, payload)
				}
			}
		})
	}
}

func TestNormalizeExternalJUnitResults(t *testing.T) {
	const report = `<testsuite name="vitest">
<testcase file="src/app.test.ts" name="test and afterEach">
<failure message="test message">test stack</failure><failure message="afterEach message">afterEach stack</failure>
</testcase>
<testcase file="src/app.test.ts" name="two errors">
<error message="first error">first cause</error><error message="second error">second cause</error>
</testcase></testsuite>`
	result, err := merge([]input{{kind: inputJUnit, name: "vitest.xml", contents: strings.NewReader(report)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`classname="src/app.test.ts"`, `tests="2" failures="1" errors="1"`, "test message", "test stack", "afterEach message", "afterEach stack", "first error", "first cause", "second error", "second cause"} {
		if !bytes.Contains(result.payload, []byte(fragment)) {
			t.Errorf("missing %q in %s", fragment, result.payload)
		}
	}
}

func TestManagedRunnerFailuresWriteReport(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"passed.json": `{"Action":"pass","Package":"example.org/go","Test":"TestPassed"}`,
		"go.json":     `{"Action":"pass","Package":"example.org/other","Test":"TestOtherPassed"}`,
		"cargo.log":   "sh: cargo: command not found\n",
		"front.xml":   `<testsuites><testsuite name="truncated">`,
		"front.log":   "Vitest was interrupted writing XML\n",
		"green.xml":   `<testsuite name="green"><testcase classname="green" name="passed"/></testsuite>`,
		"empty.xml":   `<testsuites tests="0"/>`,
		"empty.log":   "",
		"green.log":   "Vitest errored after writing its results\n",
	}
	for file, data := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	outfile := filepath.Join(dir, "merged.xml")
	err := run([]string{"-check", "-out", outfile,
		"-go", filepath.Join(dir, "passed.json"),
		"-runner", "go=1=go/other=" + filepath.Join(dir, "go.json"),
		"-runner", "rust=127=rust=" + filepath.Join(dir, "cargo.log"),
		"-runner", "junit=0=packages/empty=" + filepath.Join(dir, "empty"),
		"-runner", "junit=0=packages/front=" + filepath.Join(dir, "front"),
		"-runner", "junit=1=packages/green=" + filepath.Join(dir, "green"),
	})
	if !errors.Is(err, errTestFailures) {
		t.Fatalf("managed runner failure must return a test failure, got %v", err)
	}
	payload, err := os.ReadFile(outfile)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`name="TestPassed"`, `name="TestOtherPassed"`, `classname="go/other" name="[runner error]"`,
		`classname="rust" name="[runner error]"`, "cargo: command not found", `classname="packages/front" name="[runner error]"`,
		"Vitest was interrupted writing XML", "unexpected EOF", `classname="packages/empty" name="[runner error]"`, "zero testcases", `classname="green" name="passed"`, "Vitest errored after writing its results"} {
		if !bytes.Contains(payload, []byte(fragment)) {
			t.Errorf("missing %q in %s", fragment, payload)
		}
	}
	if err := run([]string{"-out", filepath.Join(dir, "strict.xml"), "-junit", filepath.Join(dir, "front.xml")}); err == nil {
		t.Fatal("strict -junit accepted truncated XML")
	}
}

func TestGoToolchainOutput(t *testing.T) {
	const progress = "go: downloading example.org/dependency v1.0.0\ngo: finding module for package example.org/dependency\n" +
		"go: extracting example.org/dependency v1.0.0\n"
	const checksumMismatch = "go: verifying module: checksum mismatch"
	const passed = `{"Action":"start","Package":"example.org/go"}
{"Action":"run","Package":"example.org/go","Test":"TestPassed"}
{"Action":"pass","Package":"example.org/go","Test":"TestPassed"}
{"Action":"pass","Package":"example.org/go"}
`
	for _, tt := range []struct {
		name, log string
		code      int
		want      []string
	}{
		{name: "cold cache", log: progress + passed},
		{name: "verification failure", log: passed + checksumMismatch + "\n", want: []string{checksumMismatch}},
		{name: "diagnostic after finished package", log: progress + passed + "go: runner interrupted\n", want: []string{"go: runner interrupted"}},
		{name: "nonzero exit", log: progress + passed, code: 1, want: []string{"Go test emitted unframed output", "go: downloading"}},
		{name: "no parsed packages", log: progress, want: []string{"Go test emitted unframed output", "go: finding"}},
		{name: "invalid JSON", log: progress + passed + `{"Action":`, want: []string{"invalid Go test JSON", "go: downloading"}},
		{name: "unfinished package", log: progress + strings.TrimSuffix(passed, `{"Action":"pass","Package":"example.org/go"}`+"\n"), want: []string{"Go package did not finish"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report, err := merge([]input{{kind: inputGo, runner: "go/root", exitCode: tt.code, contents: strings.NewReader(tt.log)}})
			if err != nil {
				t.Fatal(err)
			}
			if report.failed != (len(tt.want) != 0) {
				t.Fatalf("unexpected report verdict: %s", report.payload)
			}
			for _, fragment := range tt.want {
				if !bytes.Contains(report.payload, []byte(fragment)) {
					t.Errorf("missing %q in %s", fragment, report.payload)
				}
			}
		})
	}
}

func TestCargoAbnormalExitAfterFailure(t *testing.T) {
	const failed = `Running tests/smoke.rs (/tmp/smoke-42)
test bad ... FAILED

failures:

---- bad stdout ----
test failed

failures:
    bad

test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out
`
	for _, tt := range []struct {
		name, log string
		code      int
		want      []string
	}{
		{name: "normal failed test", log: failed, code: 101},
		{name: "killed after a finished failure", log: failed + strings.Repeat("cargo build progress\n", 60000) + "Killed by system\n", code: 137, want: []string{"status 137", "Killed by system"}},
		{name: "killed with an unfinished doctest", log: failed + "Doc-tests helper\nrunning 1 test\nKilled by system\n", code: 137, want: []string{"status 137", `classname="rust/doc/helper"`, "Cargo test target did not finish", "Killed by system"}},
		{name: "killed with an existing runner error", log: failed + "error: could not execute another binary\nKilled by system\n", code: 137, want: []string{"status 137", "Cargo workspace test failed", "Killed by system"}},
		{name: "unfinished target despite zero exit", log: "Running tests/smoke.rs (/tmp/smoke-42)\ntest passed ... ok\n", want: []string{"Cargo test target did not finish"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "cargo.log")
			if err := os.WriteFile(path, []byte(tt.log), 0o600); err != nil {
				t.Fatal(err)
			}
			reportPath := filepath.Join(dir, "junit.xml")
			if err := run([]string{"-check", "-out", reportPath, "-runner", fmt.Sprintf("rust=%d=rust=%s", tt.code, path)}); !errors.Is(err, errTestFailures) {
				t.Fatalf("expected a report with failures or errors, got %v", err)
			}
			payload, err := os.ReadFile(reportPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, fragment := range tt.want {
				if !bytes.Contains(payload, []byte(fragment)) {
					t.Errorf("missing %q in report (%d bytes)", fragment, len(payload))
				}
			}
			if tt.code == 101 && bytes.Contains(payload, []byte("<error")) {
				t.Fatalf("completed test failure produced an extra runner error: %s", payload)
			}
		})
	}
}

func TestCargoDocTestBatches(t *testing.T) {
	const log = `   Doc-tests guide

running 1 test
test src/lib.rs - merged_example (line 4) ... ok

test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s

running 1 test
test src/lib.rs - standalone_example (line 10) ... ok

test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s
`
	report, err := merge([]input{{kind: inputRust, contents: strings.NewReader(log)}})
	if err != nil || report.failed {
		t.Fatalf("expected a passing doctest report, got %v: %s", err, report.payload)
	}
	suites, err := readJUnit(bytes.NewReader(report.payload))
	if err != nil || len(suites) != 1 || suites[0].Name != "rust/doc/guide" || len(suites[0].Cases) != 2 {
		t.Fatalf("expected two doctests in one suite, got %v: %s", err, report.payload)
	}
	for index, want := range []string{"src/lib.rs - merged_example (line 4)", "src/lib.rs - standalone_example (line 10)"} {
		if got := suites[0].Cases[index].Name; got != want {
			t.Errorf("case %d = %q, want %q", index, got, want)
		}
	}
}

func TestCargoShouldPanicDocTestBatches(t *testing.T) {
	const log = `   Doc-tests guide

running 1 test
test src/lib.rs - foo (line 3) - should panic ... FAILED

failures:

---- src/lib.rs - foo (line 3) - should panic stdout ----
Test did not panic as expected.

failures:
    src/lib.rs - foo (line 3)

test result: FAILED. 0 passed; 1 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s

running 1 test
test src/lib.rs - standalone_example (line 10) ... ok

test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out; finished in 0.01s
`
	report, err := merge([]input{{kind: inputRust, contents: strings.NewReader(log)}})
	if err != nil || !report.failed {
		t.Fatalf("expected a failed doctest report, got %v: %s", err, report.payload)
	}
	suites, err := readJUnit(bytes.NewReader(report.payload))
	if err != nil || len(suites) != 1 || suites[0].Name != "rust/doc/guide" {
		t.Fatalf("expected both batches with one failure and no runner error, got %v: %s", err, report.payload)
	}
	if cases := suites[0].Cases; len(cases) != 2 ||
		cases[0].Name != "src/lib.rs - foo (line 3) - should panic" || len(cases[0].Failures) != 1 ||
		cases[1].Name != "src/lib.rs - standalone_example (line 10)" ||
		len(cases[1].Failures)+len(cases[1].Errors)+len(cases[1].Skipped) != 0 {
		t.Fatalf("unexpected doctest cases: %s", report.payload)
	}
}

func TestCargoResumesAfterInterruptedTarget(t *testing.T) {
	const first = `Running tests/first.rs (/tmp/first-42)
running 1 test
test first_fails ... FAILED

failures:

---- first_fails stdout ----
first target output
`
	const second = `Running tests/second.rs (/tmp/second-42)
running 1 test
test second_passes ... ok

test result: ok. 1 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out
`
	for _, tt := range []struct {
		name, before, diagnostic string
	}{
		{name: "during failure output", diagnostic: "process didn't exit successfully: first-42 (signal: 9, SIGKILL)"},
		{name: "during failure list", before: "\nfailures:\n    first_fails\nerror: test failed, to rerun pass --test first\n\nCaused by:\n", diagnostic: "  process didn't exit successfully: first-42 (signal: 9, SIGKILL)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := first + tt.before + tt.diagnostic + "\n" + second
			report, err := merge([]input{{kind: inputRust, runner: "rust", exitCode: 101, contents: strings.NewReader(log)}})
			if err != nil || !report.failed {
				t.Fatalf("expected an interrupted target to be reported, got %v: %s", err, report.payload)
			}
			suites, err := readJUnit(bytes.NewReader(report.payload))
			if err != nil || len(suites) != 2 || suites[0].Name != "rust/first-42" || suites[1].Name != "rust/second-42" {
				t.Fatalf("expected two independent targets, got %v: %s", err, report.payload)
			}
			firstCases, secondCases := suites[0].Cases, suites[1].Cases
			if len(firstCases) != 2 || firstCases[0].Name != "first_fails" || len(firstCases[0].Failures) != 1 ||
				len(firstCases[1].Errors) != 1 || firstCases[1].Errors[0].Message != "Cargo test target did not finish" || !strings.Contains(firstCases[1].Errors[0].Text, tt.diagnostic) {
				t.Fatalf("first target lost its failure or interruption: %s", report.payload)
			}
			if len(secondCases) != 1 || secondCases[0].Name != "second_passes" || hasFailure(suites[1:]) {
				t.Fatalf("second target did not pass independently: %s", report.payload)
			}
		})
	}
}

func TestCargoSummaryMustMatchBatchCounts(t *testing.T) {
	const log = `Running tests/sample.rs (/tmp/sample-12)
running 2 tests
test completed ... ok
test postponed ... ignored

test result: ok. 2 passed; 0 failed; 0 ignored; 0 measured; 0 filtered out
`
	report, err := merge([]input{{kind: inputRust, contents: strings.NewReader(log)}})
	if err != nil || !report.failed || !bytes.Contains(report.payload, []byte("Cargo test target did not finish")) {
		t.Fatalf("mismatched counts should leave the target unfinished, got %v: %s", err, report.payload)
	}
}

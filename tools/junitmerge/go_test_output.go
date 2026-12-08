package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

type goEvent struct {
	Action, Package, Test, Output, ImportPath, FailedBuild string
	Elapsed                                                float64
}

type goPackage struct {
	suite
	output      strings.Builder
	testOutput  map[string]*strings.Builder
	packageFail bool
	failedBuild string
	testFail    bool
	started     bool
	finished    bool
}

type goBuild struct {
	output   strings.Builder
	failed   bool
	reported bool
}

func readGo(reader io.Reader, runner string, exitCode int) ([]suite, error) {
	packages := make(map[string]*goPackage)
	builds := make(map[string]*goBuild)
	var packageOrder, buildOrder []string
	var unframed strings.Builder
	var hasDiagnostic bool
	scanner := logScanner(reader)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") {
			// Some go command setup errors are emitted on stderr outside test2json.
			fmt.Fprintln(&unframed, line)
			hasDiagnostic = hasDiagnostic || !goModuleProgress(line)
			continue
		}
		var event goEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			hasDiagnostic = true
			fmt.Fprintf(&unframed, "invalid Go test JSON: %v\n%s\n", err, line)
			continue
		}
		if event.Action == "build-output" || event.Action == "build-fail" {
			build := builds[event.ImportPath]
			if build == nil {
				build = &goBuild{}
				builds[event.ImportPath] = build
				buildOrder = append(buildOrder, event.ImportPath)
			}
			build.output.WriteString(event.Output)
			build.failed = build.failed || event.Action == "build-fail"
			continue
		}
		if event.Package == "" {
			continue
		}
		pkg := packages[event.Package]
		if pkg == nil {
			pkg = &goPackage{suite: suite{Name: event.Package}, testOutput: make(map[string]*strings.Builder)}
			packages[event.Package] = pkg
			packageOrder = append(packageOrder, event.Package)
		}
		if event.Test == "" {
			pkg.output.WriteString(event.Output)
			switch event.Action {
			case "start":
				pkg.started = true
			case "pass", "skip":
				pkg.finished = true
			case "fail":
				pkg.finished = true
				pkg.packageFail = true
				pkg.failedBuild = event.FailedBuild
			}
			continue
		}
		if event.Action == "run" {
			pkg.started = true
		}
		if event.Action == "output" {
			log := pkg.testOutput[event.Test]
			if log == nil {
				log = new(strings.Builder)
				pkg.testOutput[event.Test] = log
			}
			log.WriteString(event.Output)
			continue
		}
		if event.Action != "pass" && event.Action != "fail" && event.Action != "skip" {
			continue
		}
		test := testCase{ClassName: event.Package, Name: event.Test, Time: duration(event.Elapsed)}
		log := pkg.testOutput[event.Test]
		switch event.Action {
		case "fail":
			failure := detail{Message: "Go test failed"}
			if log != nil {
				failure.Text = strings.TrimSpace(log.String())
			}
			test.Failures = []detail{failure}
			pkg.testFail = true
		case "skip":
			test.Skipped = []detail{{}}
		}
		delete(pkg.testOutput, event.Test)
		pkg.Cases = append(pkg.Cases, test)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	var result []suite
	for _, name := range packageOrder {
		pkg := packages[name]
		if pkg.started && !pkg.finished {
			for _, test := range slices.Sorted(maps.Keys(pkg.testOutput)) {
				pkg.output.WriteString(pkg.testOutput[test].String())
			}
			pkg.Cases = append(pkg.Cases, runnerError(name, "Go package did not finish", pkg.output.String()))
		} else if pkg.packageFail && (pkg.failedBuild != "" || !pkg.testFail) {
			log := pkg.output.String()
			message := "Go package failed"
			if pkg.failedBuild != "" {
				message = "Go package build failed"
			}
			if build := builds[pkg.failedBuild]; build != nil {
				log = build.output.String() + log
				build.reported = true
			}
			pkg.Cases = append(pkg.Cases, runnerError(name, message, log))
		}
		result = append(result, pkg.suite)
	}
	for _, key := range buildOrder {
		build := builds[key]
		if build.failed && !build.reported {
			result = append(result, suite{Name: key, Cases: []testCase{
				runnerError(key, "Go package build failed", build.output.String()),
			}})
		}
	}
	if unframed.Len() != 0 && (exitCode != 0 || len(result) == 0 || hasDiagnostic) {
		result = append(result, suite{Name: runner, Cases: []testCase{
			runnerError(runner, "Go test emitted unframed output", unframed.String()),
		}})
	}
	return result, nil
}

func goModuleProgress(line string) bool {
	return strings.HasPrefix(line, "go: downloading ") ||
		strings.HasPrefix(line, "go: finding ") ||
		strings.HasPrefix(line, "go: extracting ")
}

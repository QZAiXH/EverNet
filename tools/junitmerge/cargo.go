package main

import (
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	cargoCase        = regexp.MustCompile(`^test (.+) \.\.\. (ok|FAILED|ignored)(?:, (.*)| <([0-9.]+)s>)?$`)
	cargoDetail      = regexp.MustCompile(`^---- (.+) (?:stdout|stderr) ----$`)
	cargoRun         = regexp.MustCompile(`^Running .+ \((.+)\)$`)
	cargoDoc         = regexp.MustCompile(`^Doc-tests (\S+)$`)
	cargoBatchStart  = regexp.MustCompile(`^running \d+ tests?$`)
	cargoSummary     = regexp.MustCompile(`^error: [0-9]+ targets? failed:$`)
	cargoTermination = regexp.MustCompile(`^\s*process didn't exit successfully:`)
	cargoResult      = regexp.MustCompile(`^test result: (ok|FAILED)\. (\d+) passed; (\d+) failed; (\d+) ignored; \d+ measured; \d+ filtered out(?:; finished in [0-9.]+s)?$`)
)

type cargoTargetPhase int

const (
	cargoFinished cargoTargetPhase = iota
	cargoRunning
	cargoFailureOutput
	cargoFailureList
)

type cargoBatch struct {
	firstCase               int
	passed, failed, ignored int
}

func (batch cargoBatch) matchesResult(line string) bool {
	match := cargoResult.FindStringSubmatch(line)
	return match != nil && (match[1] == "FAILED") == (batch.failed > 0) &&
		match[2] == strconv.Itoa(batch.passed) && match[3] == strconv.Itoa(batch.failed) &&
		match[4] == strconv.Itoa(batch.ignored)
}

func readCargo(reader io.Reader, runner string) ([]suite, error) {
	var result []suite
	var current *suite
	var batch cargoBatch
	phase := cargoFinished
	var detailCase *detail
	var diagnostic, targetLog, tentativeList strings.Builder
	var failedTest, failedTarget, listedFailure bool
	recordUnfinished := func() {
		if phase != cargoFinished {
			current.Cases = append(current.Cases, runnerError(current.Name, "Cargo test target did not finish",
				runnerLogTail(strings.NewReader(targetLog.String()))))
		}
	}
	finishBatch := func() {
		phase = cargoFinished
		detailCase = nil
		targetLog.Reset()
		tentativeList.Reset()
	}
	startBatch := func(line string) {
		phase = cargoRunning
		batch = cargoBatch{firstCase: len(current.Cases)}
		fmt.Fprintln(&targetLog, line)
	}
	scanner := logScanner(reader)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if phase != cargoFinished && cargoTermination.MatchString(line) {
			fmt.Fprintln(&targetLog, line)
			recordUnfinished()
			finishBatch()
			continue
		}
		if phase == cargoFailureList {
			candidate, indented := strings.CutPrefix(line, "    ")
			knownFailure := indented && slices.ContainsFunc(current.Cases[batch.firstCase:], func(test testCase) bool {
				return len(test.Failures) == 1 && (test.Name == candidate || strings.HasPrefix(test.Name, candidate+" - "))
			})
			switch {
			case listedFailure && batch.matchesResult(trimmed):
				finishBatch()
				continue
			case trimmed == "" || knownFailure:
				listedFailure = listedFailure || knownFailure
				fmt.Fprintln(&tentativeList, line)
				fmt.Fprintln(&targetLog, line)
				continue
			}
			// A test can print "failures:" itself. Keep the tentative lines in
			// its output when they do not form a libtest failure list.
			if detailCase != nil {
				detailCase.Text += tentativeList.String()
			}
			tentativeList.Reset()
			phase = cargoFailureOutput
		}
		if phase == cargoFailureOutput {
			fmt.Fprintln(&targetLog, line)
			if line == "failures:" {
				phase = cargoFailureList
				listedFailure = false
				fmt.Fprintln(&tentativeList, line)
				continue
			}
			if match := cargoDetail.FindStringSubmatch(trimmed); match != nil {
				if failure := cargoFailure(current.Cases[batch.firstCase:], match[1]); failure != nil {
					detailCase = failure
					continue
				}
			}
			if detailCase != nil {
				detailCase.Text += line + "\n"
			}
			continue
		}
		if phase == cargoRunning {
			if batch.failed == 0 && batch.matchesResult(trimmed) {
				finishBatch()
				continue
			}
			if line == "failures:" && batch.failed > 0 {
				phase = cargoFailureOutput
				fmt.Fprintln(&targetLog, line)
				continue
			}
		}
		var binary string
		if match := cargoRun.FindStringSubmatch(trimmed); match != nil {
			binary = filepath.Base(match[1])
		} else if match := cargoDoc.FindStringSubmatch(trimmed); match != nil {
			binary = "doc/" + match[1]
		}
		if binary != "" {
			recordUnfinished()
			finishBatch()
			result = append(result, suite{Name: "rust/" + binary})
			current = &result[len(result)-1]
			failedTarget = false
			startBatch(line)
			continue
		}
		if phase == cargoFinished && current != nil && strings.HasPrefix(current.Name, "rust/doc/") && cargoBatchStart.MatchString(trimmed) {
			startBatch(line)
			continue
		}
		if phase == cargoRunning {
			fmt.Fprintln(&targetLog, line)
		}
		if match := cargoCase.FindStringSubmatch(trimmed); phase == cargoRunning && match != nil {
			test := testCase{ClassName: current.Name, Name: match[1], Time: match[4]}
			switch match[2] {
			case "ok":
				batch.passed++
			case "FAILED":
				test.Failures = []detail{{Message: "Rust test failed"}}
				failedTest = true
				failedTarget = true
				batch.failed++
			case "ignored":
				test.Skipped = []detail{{Message: match[3]}}
				batch.ignored++
			}
			current.Cases = append(current.Cases, test)
			continue
		}
		if (failedTarget && strings.HasPrefix(trimmed, "error: test failed, to rerun")) ||
			(failedTest && cargoSummary.MatchString(trimmed)) {
			continue
		}
		if strings.HasPrefix(trimmed, "error:") || strings.HasPrefix(trimmed, "error[") ||
			strings.HasPrefix(trimmed, "process didn't exit successfully:") {
			fmt.Fprintln(&diagnostic, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	recordUnfinished()
	if diagnostic.Len() != 0 {
		result = append(result, suite{Name: runner, Cases: []testCase{
			runnerError(runner, "Cargo workspace test failed", diagnostic.String()),
		}})
	}
	return result, nil
}

func cargoFailure(cases []testCase, name string) *detail {
	for i := range cases {
		test := &cases[i]
		if test.Name == name && len(test.Failures) == 1 {
			return &test.Failures[0]
		}
	}
	return nil
}

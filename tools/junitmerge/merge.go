package main

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const maxReportSize = 32 * 1024 * 1024
const maxDiagnosticSize = 1024 * 1024

type inputKind string

const (
	inputGo    inputKind = "go"
	inputRust  inputKind = "rust"
	inputJUnit inputKind = "junit"
	inputError inputKind = "error"
)

type input struct {
	kind     inputKind
	name     string
	contents io.Reader
	runner   string
	exitCode int
	log      io.ReadSeeker
	openErr  error
}

type detail struct {
	Message string `xml:"message,attr,omitempty"`
	Type    string `xml:"type,attr,omitempty"`
	Text    string `xml:",chardata"`
}

type testCase struct {
	ClassName string   `xml:"classname,attr"`
	Name      string   `xml:"name,attr"`
	File      string   `xml:"file,attr,omitempty"`
	Time      string   `xml:"time,attr,omitempty"`
	Failures  []detail `xml:"failure"`
	Errors    []detail `xml:"error"`
	Skipped   []detail `xml:"skipped"`
}

type suite struct {
	Name     string     `xml:"name,attr"`
	Tests    string     `xml:"tests,attr"`
	Failures string     `xml:"failures,attr"`
	Errors   string     `xml:"errors,attr"`
	Skipped  string     `xml:"skipped,attr"`
	Time     string     `xml:"time,attr,omitempty"`
	Cases    []testCase `xml:"testcase"`
}

type mergedReport struct {
	payload []byte
	failed  bool
}

func merge(inputs []input) (mergedReport, error) {
	report := struct {
		XMLName xml.Name `xml:"testsuites"`
		Suites  []suite  `xml:"testsuite"`
	}{}
	byName := make(map[string]int)
	seen := make(map[string]bool)
	for _, source := range inputs {
		suites, err := source.read()
		if err != nil {
			return mergedReport{}, fmt.Errorf("%s: %w", source.name, err)
		}
		for _, item := range suites {
			if len(item.Cases) == 0 {
				continue
			}
			index, exists := byName[item.Name]
			if !exists {
				index = len(report.Suites)
				byName[item.Name] = index
				report.Suites = append(report.Suites, suite{Name: item.Name})
			}
			for _, test := range item.Cases {
				if strings.TrimSpace(test.ClassName) == "" || strings.TrimSpace(test.Name) == "" {
					return mergedReport{}, fmt.Errorf("%s: testcase requires classname and name", source.name)
				}
				id := test.ClassName + "::" + test.Name
				if seen[id] {
					return mergedReport{}, fmt.Errorf("%s: duplicate test ID %s", source.name, id)
				}
				if len(test.Failures)+len(test.Errors)+len(test.Skipped) > 1 {
					return mergedReport{}, fmt.Errorf("%s: %s has multiple results", source.name, id)
				}
				seen[id] = true
				report.Suites[index].Cases = append(report.Suites[index].Cases, test)
			}
		}
	}
	if len(seen) == 0 {
		return mergedReport{}, errors.New("no test cases to report")
	}
	var failed bool
	for i := range report.Suites {
		item := &report.Suites[i]
		var failures, broken, skipped int
		var elapsed float64
		for _, test := range item.Cases {
			failures += len(test.Failures)
			broken += len(test.Errors)
			skipped += len(test.Skipped)
			if seconds, err := strconv.ParseFloat(test.Time, 64); err == nil {
				elapsed += seconds
			}
		}
		item.Tests = strconv.Itoa(len(item.Cases))
		item.Failures = strconv.Itoa(failures)
		item.Errors = strconv.Itoa(broken)
		item.Skipped = strconv.Itoa(skipped)
		item.Time = duration(elapsed)
		failed = failed || failures != 0 || broken != 0
	}
	payload, err := xml.MarshalIndent(report, "", "  ")
	if err != nil {
		return mergedReport{}, err
	}
	if len(payload)+len(xml.Header)+1 > maxReportSize {
		return mergedReport{}, errors.New("merged JUnit exceeds 32 MiB")
	}
	return mergedReport{payload: bytes.Join([][]byte{[]byte(xml.Header), payload, []byte("\n")}, nil), failed: failed}, nil
}

func duration(seconds float64) string {
	return strconv.FormatFloat(seconds, 'f', -1, 64)
}

func runnerError(class, message, log string) testCase {
	return testCase{ClassName: class, Name: "[runner error]", Errors: []detail{{
		Message: message, Text: strings.TrimSpace(log),
	}}}
}

func (source input) read() ([]suite, error) {
	var suites []suite
	err := source.openErr
	label := source.runner
	if label == "" {
		label = string(source.kind)
	}
	if err == nil {
		switch source.kind {
		case inputGo:
			suites, err = readGo(source.contents, label, source.exitCode)
		case inputRust:
			suites, err = readCargo(source.contents, label)
		case inputJUnit:
			suites, err = readJUnit(source.contents)
		case inputError:
			return []suite{{Name: source.name, Cases: []testCase{
				runnerError(source.name, "test runner did not provide a report", runnerLog(source.contents)),
			}}}, nil
		default:
			err = fmt.Errorf("unknown format %q", source.kind)
		}
	}
	if source.runner == "" {
		return suites, err
	}
	var message string
	abnormalCargoExit := source.kind == inputRust && source.exitCode != 0 && source.exitCode != 101
	switch {
	case abnormalCargoExit:
		message = fmt.Sprintf("Cargo test runner exited unexpectedly with status %d", source.exitCode)
		if err != nil {
			message += fmt.Sprintf(": %v", err)
		}
	case err != nil:
		message = fmt.Sprintf("invalid %s report: %v", source.kind, err)
	case source.exitCode != 0 && !hasFailure(suites):
		message = fmt.Sprintf("test runner exited with status %d without reporting a failure", source.exitCode)
	default:
		return suites, nil
	}
	var test testCase
	if abnormalCargoExit {
		test = runnerError(label, message, runnerLogTail(source.log))
		if hasFailure(suites) {
			test.Name = "[runner exit]"
		}
	} else {
		test = runnerError(label, message, runnerLog(source.log))
	}
	return append(suites, suite{Name: label, Cases: []testCase{
		test,
	}}), nil
}

func hasFailure(suites []suite) bool {
	for _, item := range suites {
		for _, test := range item.Cases {
			if len(test.Failures)+len(test.Errors) != 0 {
				return true
			}
		}
	}
	return false
}

func runnerLog(reader io.Reader) string {
	if reader == nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxDiagnosticSize+1))
	if err != nil {
		return string(data) + "\nCould not read runner log: " + err.Error()
	}
	if len(data) > maxDiagnosticSize {
		return string(data[:maxDiagnosticSize]) + "\n[runner log truncated at 1 MiB]"
	}
	return string(data)
}

func runnerLogTail(reader io.ReadSeeker) string {
	if reader == nil {
		return ""
	}
	size, err := reader.Seek(0, io.SeekEnd)
	if err != nil {
		return "Could not find runner log tail: " + err.Error()
	}
	offset := max(0, size-maxDiagnosticSize)
	if _, err := reader.Seek(offset, io.SeekStart); err != nil {
		return "Could not read runner log tail: " + err.Error()
	}
	log := runnerLog(reader)
	if offset != 0 {
		return "[last 1 MiB of runner log]\n" + log
	}
	return log
}

func readLimited(reader io.Reader) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, maxReportSize+1))
	if err == nil && len(payload) > maxReportSize {
		return nil, errors.New("input exceeds 32 MiB")
	}
	return payload, err
}

func readJUnit(reader io.Reader) ([]suite, error) {
	payload, err := readLimited(reader)
	if err != nil {
		return nil, err
	}
	if bytes.Contains(payload, []byte("<!DOCTYPE")) {
		return nil, errors.New("JUnit must not contain a DOCTYPE")
	}
	decoder := xml.NewDecoder(bytes.NewReader(payload))
	type externalSuite struct {
		Name     string          `xml:"name,attr"`
		Tests    *string         `xml:"tests,attr"`
		Failures *string         `xml:"failures,attr"`
		Errors   *string         `xml:"errors,attr"`
		Skipped  *string         `xml:"skipped,attr"`
		Cases    []testCase      `xml:"testcase"`
		Children []externalSuite `xml:"testsuite"`
	}
	var root struct {
		XMLName xml.Name
		externalSuite
	}
	if err := decoder.Decode(&root); err != nil {
		return nil, err
	}
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch node := token.(type) {
		case xml.Comment:
			continue
		case xml.CharData:
			if len(bytes.TrimSpace(node)) == 0 {
				continue
			}
		}
		return nil, errors.New("trailing data after JUnit root")
	}
	if root.XMLName.Space != "" || (root.XMLName.Local != "testsuite" && root.XMLName.Local != "testsuites") {
		return nil, errors.New("expected testsuites or testsuite root")
	}
	var result []suite
	type counts [4]int
	var visit func(externalSuite) (counts, error)
	visit = func(item externalSuite) (counts, error) {
		totals := counts{len(item.Cases), 0, 0, 0}
		for i := range item.Cases {
			test := &item.Cases[i]
			if strings.TrimSpace(test.ClassName) == "" {
				test.ClassName = test.File
			}
			if strings.TrimSpace(test.ClassName) == "" || strings.TrimSpace(test.Name) == "" {
				return counts{}, errors.New("testcase requires classname or file, and name")
			}
			test.Failures = combineDetails(test.Failures)
			test.Errors = combineDetails(test.Errors)
			if len(test.Failures)+len(test.Errors)+len(test.Skipped) > 1 {
				return counts{}, fmt.Errorf("%s::%s has multiple results", test.ClassName, test.Name)
			}
			totals[1] += len(test.Failures)
			totals[2] += len(test.Errors)
			totals[3] += len(test.Skipped)
		}
		if len(item.Cases) != 0 {
			result = append(result, suite{Name: item.Name, Cases: item.Cases})
		}
		for _, child := range item.Children {
			childTotals, err := visit(child)
			if err != nil {
				return counts{}, err
			}
			for i, count := range childTotals {
				totals[i] += count
			}
		}
		for i, attribute := range [...]struct {
			name  string
			value *string
		}{
			{"tests", item.Tests}, {"failures", item.Failures}, {"errors", item.Errors}, {"skipped", item.Skipped},
		} {
			if attribute.value == nil {
				continue
			}
			declared, err := strconv.Atoi(*attribute.value)
			if err != nil || declared != totals[i] {
				return counts{}, fmt.Errorf("JUnit suite %q declares %s=%q, parsed %d", item.Name, attribute.name, *attribute.value, totals[i])
			}
		}
		if totals[0] == 0 {
			return counts{}, fmt.Errorf("JUnit suite %q contains zero testcases", item.Name)
		}
		return totals, nil
	}
	if _, err := visit(root.externalSuite); err != nil {
		return nil, err
	}
	return result, nil
}

func combineDetails(details []detail) []detail {
	if len(details) < 2 {
		return details
	}
	var messages, bodies, types []string
	for _, item := range details {
		if item.Message != "" {
			messages = append(messages, item.Message)
		}
		if item.Text != "" {
			bodies = append(bodies, item.Text)
		}
		if item.Type != "" {
			types = append(types, item.Type)
		}
	}
	return []detail{{Message: strings.Join(messages, "\n"), Text: strings.Join(bodies, "\n\n"), Type: strings.Join(types, ", ")}}
}

func logScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxReportSize)
	return scanner
}

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var errTestFailures = errors.New("merged report contains failures or errors")

func run(args []string) error {
	flags := flag.NewFlagSet("junitmerge", flag.ContinueOnError)
	output := flags.String("out", "junit.xml", "output JUnit XML path")
	check := flags.Bool("check", false, "return 1 for failures or errors after writing the report")
	var inputs []input
	var files []*os.File
	defer func() {
		for _, file := range files {
			file.Close()
		}
	}()
	open := func(path string) (*os.File, error) {
		f, err := os.Open(path)
		if err == nil {
			files = append(files, f)
		}
		return f, err
	}
	for _, option := range []struct {
		kind inputKind
		help string
	}{
		{inputGo, "Go test -json log (repeatable)"},
		{inputRust, "Cargo test log (repeatable)"},
		{inputJUnit, "strict JUnit XML report (repeatable)"},
		{inputError, "runner failure as suite=log-path (repeatable)"},
	} {
		flags.Func(string(option.kind), option.help, func(value string) error {
			name, path := value, value
			if option.kind == inputError {
				var ok bool
				name, path, ok = strings.Cut(value, "=")
				if !ok || name == "" || path == "" {
					return errors.New("expected suite=log-path")
				}
			}
			file, err := open(path)
			if err != nil {
				return err
			}
			inputs = append(inputs, input{kind: option.kind, name: name, contents: file})
			return nil
		})
	}
	flags.Func("runner", "runner as format=exit-code=suite=path (JUnit path is the .xml/.log base)", func(value string) error {
		fields := strings.SplitN(value, "=", 4)
		if len(fields) != 4 || fields[2] == "" || fields[3] == "" {
			return errors.New("expected format=exit-code=suite=path")
		}
		status, err := strconv.Atoi(fields[1])
		if err != nil || status < 0 {
			return fmt.Errorf("invalid runner exit code %q", fields[1])
		}
		kind, name, path := inputKind(fields[0]), fields[2], fields[3]
		source := input{kind: kind, name: path, runner: name, exitCode: status}
		switch kind {
		case inputGo, inputRust:
			file, err := open(path)
			if err != nil {
				return err
			}
			info, err := file.Stat()
			if err != nil {
				return err
			}
			source.contents = file
			source.log = io.NewSectionReader(file, 0, info.Size())
		case inputJUnit:
			source.contents, source.openErr = open(path + ".xml")
			log, err := open(path + ".log")
			if err != nil {
				return err
			}
			source.log = log
		default:
			return fmt.Errorf("unknown runner format %q", kind)
		}
		inputs = append(inputs, source)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || len(inputs) == 0 {
		return errors.New("provide one or more -go, -rust, -junit, -error or -runner inputs")
	}
	report, err := merge(inputs)
	if err != nil {
		return err
	}
	if err := writeAtomic(*output, bytes.NewReader(report.payload)); err != nil {
		return err
	}
	if *check && report.failed {
		return errTestFailures
	}
	return nil
}

func writeAtomic(outPath string, report io.Reader) error {
	info, err := os.Lstat(outPath)
	if err == nil && info.IsDir() {
		return fmt.Errorf("JUnit output path is a directory: %s", outPath)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(outPath), ".junitmerge-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := io.Copy(temp, report); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), outPath)
}

func main() {
	if err := run(os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "junitmerge:", err)
		os.Exit(1)
	}
}

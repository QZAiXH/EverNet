package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

func TestWriteAtomic(t *testing.T) {
	t.Run("replace complete report", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "report.xml")
		if err := writeAtomic(out, strings.NewReader("previous")); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomic(out, strings.NewReader("complete report")); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(out); err != nil || string(got) != "complete report" {
			t.Fatalf("report = %q, %v", got, err)
		}
	})
	t.Run("reject existing directory", func(t *testing.T) {
		parent := t.TempDir()
		out := filepath.Join(parent, "report.xml")
		if err := os.Mkdir(out, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := writeAtomic(out, strings.NewReader("report")); err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("expected directory error, got %v", err)
		}
		if entries, err := os.ReadDir(out); err != nil || len(entries) != 0 {
			t.Fatalf("directory should be empty, got %v (%v)", entries, err)
		}
		assertNoReportTemps(t, parent)
	})
	t.Run("keep existing report on partial write", func(t *testing.T) {
		parent := t.TempDir()
		out := filepath.Join(parent, "report.xml")
		if err := os.WriteFile(out, []byte("previous"), 0o600); err != nil {
			t.Fatal(err)
		}
		readErr := errors.New("interrupted stream")
		if err := writeAtomic(out, io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(readErr))); !errors.Is(err, readErr) {
			t.Fatalf("expected interrupted stream error, got %v", err)
		}
		if got, err := os.ReadFile(out); err != nil || string(got) != "previous" {
			t.Fatalf("previous report = %q, %v", got, err)
		}
		assertNoReportTemps(t, parent)
	})
	t.Run("reject directory created before rename", func(t *testing.T) {
		parent := t.TempDir()
		out := filepath.Join(parent, "report.xml")
		reader := readFunc(func(buf []byte) (int, error) {
			temps, err := filepath.Glob(filepath.Join(parent, ".junitmerge-*.tmp"))
			if err != nil || len(temps) != 1 {
				t.Fatalf("expected one temporary file next to the report, got %v (%v)", temps, err)
			}
			if err := os.Mkdir(out, 0o700); err != nil {
				t.Fatal(err)
			}
			return copy(buf, "complete report"), io.EOF
		})
		var renameErr *os.LinkError
		if err := writeAtomic(out, reader); !errors.As(err, &renameErr) || renameErr.Op != "rename" {
			t.Fatalf("expected rename to reject directory, got %v", err)
		}
		if entries, err := os.ReadDir(out); err != nil || len(entries) != 0 {
			t.Fatalf("directory should be empty, got %v (%v)", entries, err)
		}
		assertNoReportTemps(t, parent)
	})
}

func assertNoReportTemps(t *testing.T, dir string) {
	t.Helper()
	if temps, err := filepath.Glob(filepath.Join(dir, ".junitmerge-*.tmp")); err != nil || len(temps) != 0 {
		t.Fatalf("temporary reports left behind: %v (%v)", temps, err)
	}
}

type readFunc func([]byte) (int, error)

func (f readFunc) Read(buf []byte) (int, error) { return f(buf) }

package v1_test

import (
	"encoding/json"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestNoGRPCArtifactsGenerated(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	const grpc = "google.golang.org/grpc"
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, "_grpc.pb.go") {
			t.Errorf("forbidden generated file: %s", path)
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imported := range file.Imports {
			name, err := strconv.Unquote(imported.Path.Value)
			if err != nil {
				return err
			}
			if name == grpc || strings.HasPrefix(name, grpc+"/") {
				t.Errorf("forbidden direct import %q in %s", name, path)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	command := exec.Command("go", "mod", "edit", "-json", filepath.Join(root, "go.mod"))
	command.Dir = root
	moduleFile, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	var module struct {
		Module  struct{ Path string }
		Replace []json.RawMessage
		Require []struct {
			Path     string
			Indirect bool
		}
	}
	if err := json.Unmarshal(moduleFile, &module); err != nil {
		t.Fatal(err)
	}
	if module.Module.Path != "github.com/QZAiXH/EverNet/protocol" || len(module.Replace) != 0 {
		t.Fatalf("unexpected module identity or replace directives: %s", moduleFile)
	}
	// Kratos v3.0.0 imports gRPC internally from its HTTP transport and error packages.
	for _, dependency := range module.Require {
		if dependency.Path == "github.com/egoist/mygo" || strings.HasPrefix(dependency.Path, "github.com/egoist/mygo/") {
			t.Errorf("forbidden desktop dependency: %s", dependency.Path)
		}
		if !dependency.Indirect && (dependency.Path == grpc || strings.HasPrefix(dependency.Path, grpc+"/")) {
			t.Errorf("forbidden direct dependency: %s", dependency.Path)
		}
	}

	config, err := os.ReadFile(filepath.Join(root, "buf.gen.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(config), "\n") {
		line, _, _ = strings.Cut(line, "#")
		if strings.Contains(strings.ToLower(line), "grpc") {
			t.Errorf("forbidden gRPC plugin configuration: %s", line)
		}
	}
}

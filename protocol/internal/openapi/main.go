// The Kratos protobuf JSON codec uses application/protojson for the same
// message mapping as application/json. Publish both media types in OpenAPI.
package main

import (
	"fmt"
	"os"
	"os/exec"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"
	"gopkg.in/yaml.v3"
)

func main() {
	if err := generate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate() error {
	command := exec.Command("protoc-gen-openapi")
	command.Stdin, command.Stderr = os.Stdin, os.Stderr
	payload, err := command.Output()
	if err != nil {
		return fmt.Errorf("protoc-gen-openapi: %w", err)
	}
	var response pluginpb.CodeGeneratorResponse
	if err := proto.Unmarshal(payload, &response); err != nil {
		return err
	}
	for _, file := range response.File {
		if file.GetName() != "openapi.yaml" {
			continue
		}
		content, err := addProtoJSON(file.GetContent())
		if err != nil {
			return err
		}
		file.Content = proto.String(content)
	}
	payload, err = proto.Marshal(&response)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(payload)
	return err
}

func addProtoJSON(content string) (string, error) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte(content), &document); err != nil {
		return "", err
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 {
		return "", fmt.Errorf("expected an OpenAPI YAML document")
	}
	paths := lookup(document.Content[0], "paths")
	if paths == nil || paths.Kind != yaml.MappingNode {
		return "", fmt.Errorf("OpenAPI document has no paths")
	}
	for i := 1; i < len(paths.Content); i += 2 {
		path := paths.Content[i]
		for j := 1; j < len(path.Content); j += 2 {
			responses := lookup(path.Content[j], "responses")
			if responses == nil || responses.Kind != yaml.MappingNode {
				continue
			}
			for k := 1; k < len(responses.Content); k += 2 {
				media := lookup(responses.Content[k], "content")
				if standard := lookup(media, "application/json"); standard != nil && lookup(media, "application/protojson") == nil {
					media.Content = append(media.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "application/protojson"}, standard)
				}
			}
		}
	}
	encoded, err := yaml.Marshal(&document)
	return string(encoded), err
}

func lookup(node *yaml.Node, field string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == field {
			return node.Content[i+1]
		}
	}
	return nil
}

// The Kratos protobuf JSON codec uses application/protojson for the same
// message mapping as application/json. Publish both media types in OpenAPI.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/QZAiXH/EverNet/protocol/internal/limits"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/pluginpb"
	"gopkg.in/yaml.v3"
)

const revocationsWebSocketPath = "/v1/s5/revocations/ws"

func main() {
	if err := generate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate() error {
	payload, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	payload, err = bindStreamingRoutes(payload)
	if err != nil {
		return err
	}
	command := exec.Command("protoc-gen-openapi")
	command.Stdin, command.Stderr = bytes.NewReader(payload), os.Stderr
	payload, err = command.Output()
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

func bindStreamingRoutes(payload []byte) ([]byte, error) {
	var request pluginpb.CodeGeneratorRequest
	if err := proto.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	changed := false
	for _, file := range request.GetProtoFile() {
		if file.GetPackage() != "evernet.v1" {
			continue
		}
		for _, service := range file.GetService() {
			for _, method := range service.GetMethod() {
				var rule annotations.HttpRule
				switch service.GetName() + "." + method.GetName() {
				case "UnifiedRevocationService.S5WatchRevocationsWebSocket":
					rule.Pattern = &annotations.HttpRule_Get{Get: revocationsWebSocketPath}
				case "DiagnosticService.UploadDiagnosticBundle":
					rule.Pattern = &annotations.HttpRule_Post{Post: "/v1/s5/diagnostics"}
				default:
					continue
				}
				if method.Options == nil {
					method.Options = new(descriptorpb.MethodOptions)
				}
				proto.SetExtension(method.Options, annotations.E_Http, &rule)
				changed = true
			}
		}
	}
	if changed {
		return proto.Marshal(&request)
	}
	return payload, nil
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
	s4 := false
	for i := 1; i < len(paths.Content); i += 2 {
		name := paths.Content[i-1].Value
		path := paths.Content[i]
		for j := 1; j < len(path.Content); j += 2 {
			operation := path.Content[j]
			responses := lookup(operation, "responses")
			if responses == nil || responses.Kind != yaml.MappingNode {
				continue
			}
			if strings.HasPrefix(name, "/v1/s2/") || strings.HasPrefix(name, "/v1/s5/") {
				if err := amendS2Operation(name, operation, responses); err != nil {
					return "", err
				}
				addProtoJSONMedia(lookup(lookup(operation, "requestBody"), "content"))
			}
			if strings.HasPrefix(name, "/v1/s4/") {
				s4 = true
				if err := amendS4Operation(name, operation, responses); err != nil {
					return "", err
				}
				addProtoJSONMedia(lookup(lookup(operation, "requestBody"), "content"))
			}
			for k := 1; k < len(responses.Content); k += 2 {
				addProtoJSONMedia(lookup(responses.Content[k], "content"))
			}
		}
	}
	if s4 {
		if err := addS4OfflineCache(document.Content[0], paths); err != nil {
			return "", err
		}
	}
	schemas := lookup(lookup(document.Content[0], "components"), "schemas")
	if access := lookup(schemas, "ServiceAccess"); access != nil {
		items := lookup(lookup(lookup(access, "properties"), "ports"), "items")
		if err := appendField(items, "minimum", 1); err != nil {
			return "", err
		}
		if err := appendField(items, "maximum", 65535); err != nil {
			return "", err
		}
	}
	encoded, err := yaml.Marshal(&document)
	return string(encoded), err
}

func amendS2Operation(path string, operation, responses *yaml.Node) error {
	if err := appendField(responses, "default", controlPlaneError()); err != nil {
		return err
	}
	switch path {
	case "/v1/s5/login:resetPassword", "/v1/s2/permitSigningKeys", "/v1/s2/registrationChallenges", "/v1/s2/devices":
	default:
		if err := appendField(operation, "security", []map[string][]string{{"S2DeviceSignature": {}}}); err != nil {
			return err
		}
	}
	switch path {
	case "/v1/s5/diagnostics":
		return diagnosticUpload(operation)
	case "/v1/s5/revocations", "/v1/s5/revocations/sse", revocationsWebSocketPath:
		if err := requireQueryParameter(operation, "afterCursor"); err != nil {
			return err
		}
		if path == "/v1/s5/revocations" {
			return amendS4PageLimit(path, operation)
		}
	case "/v1/s2/spaces/{spaceId}/rooms/{roomIdB64}":
		return requireQueryParameter(operation, "bindingId")
	case "/v1/s2/spaces/{spaceId}/members/{mxidB64}":
		return requireQueryParameter(operation, "membershipId")
	case "/v1/s2/spaces/{spaceId}/invites:create":
		if required := lookup(lookup(operation, "requestBody"), "required"); required != nil {
			required.Value = "false"
		}
	}
	switch path {
	case "/v1/s5/revocations/sse", revocationsWebSocketPath:
		return amendRevocationStream(path, responses, path == revocationsWebSocketPath)
	}
	return nil
}

func controlPlaneError() map[string]any {
	return map[string]any{
		"description": "Control plane error",
		"content": map[string]any{"application/json": map[string]any{
			"schema": map[string]string{"$ref": "#/components/schemas/ErrorResponse"},
		}},
	}
}

func amendRevocationStream(path string, responses *yaml.Node, websocket bool) error {
	for i := 0; i < len(responses.Content); i += 2 {
		status, response := responses.Content[i], responses.Content[i+1]
		if status.Value != "200" {
			continue
		}
		payload := lookup(lookup(lookup(response, "content"), "application/json"), "schema")
		if payload == nil {
			return fmt.Errorf("missing generated stream payload for %s", path)
		}
		if websocket {
			status.Value = "101"
			return response.Encode(map[string]any{"description": "Switching Protocols", "x-message-schema": payload})
		}
		return response.Encode(map[string]any{
			"description": "Revocation stream with message and terminal error events",
			"content": map[string]any{"text/event-stream": map[string]any{
				"schema":           map[string]string{"type": "string"},
				"x-message-schema": payload,
				"x-error-schema":   map[string]string{"$ref": "#/components/schemas/ErrorResponse"},
			}},
		})
	}
	return fmt.Errorf("missing generated stream response for %s", path)
}

func requireQueryParameter(operation *yaml.Node, name string) error {
	parameter := queryParameter(operation, name)
	if parameter == nil {
		return fmt.Errorf("missing generated query parameter %s", name)
	}
	return appendField(parameter, "required", true)
}

func queryParameter(operation *yaml.Node, name string) *yaml.Node {
	if parameters := lookup(operation, "parameters"); parameters != nil {
		for _, parameter := range parameters.Content {
			if key, location := lookup(parameter, "name"), lookup(parameter, "in"); key != nil &&
				key.Value == name && location != nil && location.Value == "query" {
				return parameter
			}
		}
	}
	return nil
}

func addProtoJSONMedia(media *yaml.Node) {
	if standard := lookup(media, "application/json"); standard != nil && lookup(media, "application/protojson") == nil {
		media.Content = append(media.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "application/protojson"}, standard)
	}
}

func appendField(node *yaml.Node, name string, value any) error {
	var encoded yaml.Node
	if err := encoded.Encode(value); err != nil {
		return err
	}
	node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, &encoded)
	return nil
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

func diagnosticUpload(operation *yaml.Node) error {
	if err := appendField(operation, "parameters", []map[string]any{{
		"name": "Content-Length", "in": "header", "required": true,
		"schema": map[string]any{"type": "integer", "minimum": 1, "maximum": limits.DiagnosticMaxBytes},
	}}); err != nil {
		return err
	}
	return appendField(operation, "requestBody", map[string]any{
		"required": true, "content": map[string]any{
			"application/zip": map[string]any{"schema": map[string]any{"type": "string", "format": "binary", "maxLength": limits.DiagnosticMaxBytes}},
		},
	})
}

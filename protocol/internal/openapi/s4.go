package main

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

func amendS4Operation(path string, operation, responses *yaml.Node) error {
	if err := appendField(responses, "default", controlPlaneError()); err != nil {
		return err
	}
	if err := appendField(operation, "security", []map[string][]string{{"S2DeviceSignature": {}}}); err != nil {
		return err
	}
	switch path {
	case "/v1/s4/fileRevocations", "/v1/s4/fileRevocations/sse", fileRevocationsWebSocketPath:
		if err := requireQueryParameter(operation, "afterCursor"); err != nil {
			return err
		}
	}
	switch path {
	case "/v1/s4/fileRevocations/sse", fileRevocationsWebSocketPath:
		return amendRevocationStream(path, responses, path == fileRevocationsWebSocketPath)
	}
	if id := lookup(operation, "operationId"); id != nil {
		switch id.Value {
		case "S4FileService_ListSpaceFiles", "S4FileService_ListDirectFiles",
			"S4FileService_ListFileGrants", "S4FileRevocationService_ListFileRevocations":
			return amendS4PageLimit(path, operation)
		}
	}
	return nil
}

func amendS4PageLimit(path string, operation *yaml.Node) error {
	schema := lookup(queryParameter(operation, "limit"), "schema")
	if schema == nil || schema.Kind != yaml.MappingNode {
		return fmt.Errorf("%s: missing generated limit query schema", path)
	}
	for _, bound := range []struct {
		name  string
		value int
	}{{"minimum", 1}, {"maximum", 100}, {"default", 50}} {
		if lookup(schema, bound.name) == nil {
			if err := appendField(schema, bound.name, bound.value); err != nil {
				return err
			}
		}
	}
	return nil
}

func addS4OfflineCache(root, paths *yaml.Node) error {
	schemes := lookup(lookup(root, "components"), "securitySchemes")
	if lookup(schemes, "S2DeviceSignature") == nil {
		return fmt.Errorf("missing S2DeviceSignature for S4 operations")
	}
	for _, scheme := range []struct{ name, header, description string }{
		{"S4UploadTicket", "EverNet-Upload-Ticket", "Short-lived single-use ticket from CreateChatAttachmentSource"},
		{"S4FilePermit", "EverNet-File-Permit", "Compact JWS with typ=evernet-file-permit-v1"},
	} {
		if err := appendField(schemes, scheme.name, map[string]string{
			"type": "apiKey", "in": "header", "name": scheme.header, "description": scheme.description,
		}); err != nil {
			return err
		}
	}
	var path yaml.Node
	if err := yaml.Unmarshal([]byte(s4OfflineCache), &path); err != nil {
		return err
	}
	paths.Content = append(paths.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: "/v1/s4/offlineCache/{content_id}"}, path.Content[0])
	return nil
}

const s4OfflineCache = `put:
  tags: [S4FileService]
  operationId: S4FileService_UploadOfflineCache
  description: >-
    Independent non-buffered HTTP upload. The EverNet-S2 body digest is the ticket's
    declared B64(ciphertext_sha256). The ticket binds content_id, source_id,
    creator_device_ref, ciphertext_size, ciphertext_sha256 and pieces_root.
    Require the exact Content-Length. Stream and verify size, SHA-256 and BEP 52
    pieces_root before inserting ciphertext into the cache. The upload uses a
    separate 30-second idle deadline renewed on progress. The per-request cap
    defaults to 10 MiB and can be set to zero to disable caching.
  x-evernet-s2-body-digest: B64(ciphertext_sha256)
  security:
    - S2DeviceSignature: []
      S4UploadTicket: []
  parameters:
    - name: content_id
      in: path
      required: true
      schema: {type: string, pattern: '^[0-9a-f]{64}$'}
    - name: Content-Length
      in: header
      required: true
      schema: {type: integer, format: int64, minimum: 1}
  requestBody:
    required: true
    content:
      application/octet-stream:
        schema: {type: string, format: binary}
  responses:
    '204': {description: Verified ciphertext accepted}
    default:
      description: Control plane error
      content:
        application/json:
          schema: {$ref: '#/components/schemas/ErrorResponse'}
        application/protojson:
          schema: {$ref: '#/components/schemas/ErrorResponse'}
get:
  tags: [S4FileService]
  operationId: S4FileService_DownloadOfflineCache
  description: >-
    Independent non-buffered HTTP download. Sign the empty request body digest
    B64(SHA-256(empty)). Verify Permit content and caller device and recheck live
    revocations before returning a byte range. Renew the 30-second idle deadline
    on progress. A cache miss permits P2P fallback.
  x-evernet-s2-body-digest: B64(SHA-256(empty))
  security:
    - S2DeviceSignature: []
      S4FilePermit: []
  parameters:
    - name: content_id
      in: path
      required: true
      schema: {type: string, pattern: '^[0-9a-f]{64}$'}
    - name: Range
      in: header
      required: true
      schema: {type: string}
  responses:
    '206':
      description: Ciphertext byte range
      headers:
        Content-Range:
          schema: {type: string}
        Content-Length:
          schema: {type: integer, format: int64}
      content:
        application/octet-stream:
          schema: {type: string, format: binary}
    default:
      description: Control plane error
      content:
        application/json:
          schema: {$ref: '#/components/schemas/ErrorResponse'}
        application/protojson:
          schema: {$ref: '#/components/schemas/ErrorResponse'}
`

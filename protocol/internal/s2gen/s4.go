package main

import (
	"fmt"
	"regexp"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"
)

const generatedS4WSResponse = `export interface WatchFileRevocationsWebSocketResponse {
  batch?: S4FileRevocationBatch | undefined;
  error?: ErrorResponse | undefined;
}`

const wireS4WSResponse = `export type WatchFileRevocationsWebSocketResponse =
  | { batch: S4FileRevocationBatch; error?: never }
  | { batch?: never; error: ErrorResponse };`

const generatedS4SourceTarget = `  spaceId?: string | undefined;
  visitorDeviceRef?: string | undefined;
}`

const wireS4SourceTarget = `} & (
  | { spaceId: string; visitorDeviceRef?: never }
  | { spaceId?: never; visitorDeviceRef: string }
);`

var s4TSInt64 = regexp.MustCompile(`(?m)(^  (?:boundAt|ciphertextSize|plaintextSize|publishedAt|hardExp|uploadTicketExp|blockIndex|exp|leaseExp)\?:(?: |\n    \| ))number\b`)

func amendS4FileTypes(file *pluginpb.CodeGeneratorResponse_File) error {
	content := file.GetContent()
	if strings.Count(content, generatedS4WSResponse) != 1 || len(s4TSInt64.FindAllString(content, -1)) != 12 {
		return fmt.Errorf("%s: unexpected S4 WebSocket or 64-bit fields", file.GetName())
	}
	content = strings.Replace(content, generatedS4WSResponse, wireS4WSResponse, 1)
	content = s4TSInt64.ReplaceAllString(content, "${1}string")
	for _, name := range []string{"S4FileSource", "CreateFileSourceRequest"} {
		header := "export interface " + name + " {"
		start := strings.Index(content, header)
		if start < 0 {
			return fmt.Errorf("%s: missing %s interface", file.GetName(), name)
		}
		end := strings.Index(content[start:], "\n}")
		if end < 0 {
			return fmt.Errorf("%s: unclosed %s interface", file.GetName(), name)
		}
		end += start + len("\n}")
		declaration := content[start:end]
		if !strings.HasSuffix(declaration, generatedS4SourceTarget) {
			return fmt.Errorf("%s: unexpected %s target layout", file.GetName(), name)
		}
		body := strings.TrimSuffix(strings.TrimPrefix(declaration, header), generatedS4SourceTarget)
		content = content[:start] + "export type " + name + " = {" + body + wireS4SourceTarget + content[end:]
	}
	file.Content = proto.String(content)
	return nil
}

var s4HandlerInput = regexp.MustCompile(`(?m)^\t\tvar in (\w+Request)\n`)
var pageClient = regexp.MustCompile(`(?ms)^(func \(c \*\w+HTTPClientImpl\) (?:ListSpaceFiles|ListDirectFiles|ListFileGrants|DiscoverFileSeeders|S5ListRevocations)\([^\n]*\{\n)(.*?)(^\tif err != nil \{\n\t\treturn nil, err\n\t\}\n\treturn &out, nil\n})`)
var s4BuildPath = regexp.MustCompile(`(?m)^\tpath := http\.BuildPath\(pattern, in[^\n]*\)$`)

func amendS4FileHTTP(file *pluginpb.CodeGeneratorResponse_File) error {
	content := file.GetContent()
	if len(s4HandlerInput.FindAllString(content, -1)) != 22 || len(s4BuildPath.FindAllString(content, -1)) != 22 ||
		len(pageClient.FindAllString(content, -1)) != 4 {
		return fmt.Errorf("%s: unexpected S4 handler or client layout", file.GetName())
	}
	content = strings.ReplaceAll(content, "\t\tif err := ctx.BindQuery(&in); err != nil {\n\t\t\treturn err\n\t\t}\n", "")
	content = s4HandlerInput.ReplaceAllString(content, "${0}\t\tif err := bindS4URL(ctx, &in); err != nil {\n\t\t\treturn err\n\t\t}\n")
	content = strings.ReplaceAll(content, "\t\thttp.SetOperation(ctx, OperationS4", "\t\tif err := validateS4HTTPInput(&in); err != nil {\n\t\t\treturn err\n\t\t}\n\t\thttp.SetOperation(ctx, OperationS4")
	content = s4BuildPath.ReplaceAllString(content, "\tpath, err := buildS4HTTPPath(pattern, in)\n\tif err != nil {\n\t\treturn nil, err\n\t}")
	content = strings.ReplaceAll(content, "\terr := c.cc.Invoke(", "\terr = c.cc.Invoke(")
	content = withPageRetry(content)
	for _, reply := range s3ClientReply.FindAllStringSubmatch(content, -1) {
		content += fmt.Sprintf("\nfunc (m *%s) UnmarshalJSON(data []byte) error {\n\treturn unmarshalHTTPJSON.Unmarshal(data, m)\n}\n", reply[1])
	}
	file.Content = proto.String(content)
	return nil
}

func withPageRetry(content string) string {
	return pageClient.ReplaceAllStringFunc(content, func(source string) string {
		parts := pageClient.FindStringSubmatch(source)
		body := strings.ReplaceAll(parts[2], "\t\treturn nil, err\n", "\t\treturn err\n")
		body = strings.Replace(body, "\tvar out ", "", 1)
		response, body, _ := strings.Cut(body, "\n")
		body = strings.Replace(body, "\terr = c.cc.Invoke(", "\treturn c.cc.Invoke(", 1)
		body = strings.Replace(body, "\terr := invokeRevocations(", "\treturn invokeRevocations(", 1)
		body = strings.ReplaceAll(body, "\topts = append(", "\tcallOpts := append(")
		body = strings.ReplaceAll(body, "&out, opts...)", "&out, callOpts...)")
		if response == "S5ListRevocationsResponse" {
			body = strings.Replace(body, "return invokeRevocations(", "if err := invokeRevocations(", 1)
			body = strings.TrimSuffix(body, "\n") + "; err != nil {\n\t\treturn err\n\t}\n\treturn out.GetBatch().ValidateAfter(in.GetAfterCursor(), false)\n"
		}
		body = strings.ReplaceAll(strings.TrimSuffix(body, "\n"), "\n", "\n\t")
		return parts[1] + "\tvar out " + response + "\n\terr := RetryS4Page(ctx, in, func(in *" +
			strings.TrimSuffix(response, "Response") + "Request) error {\n\t" + body + "\n\t})\n" + parts[3]
	})
}

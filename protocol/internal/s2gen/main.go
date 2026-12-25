package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/QZAiXH/EverNet/protocol/internal/limits"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"
)

const generatedWSResponse = `export interface S5WatchRevocationsWebSocketResponse {
  batch?:
    | S5RevocationBatch
    | undefined;
  /** Terminal structured error when the connection has already been upgraded. */
  error?: ErrorResponse | undefined;
}`

const wireWSResponse = `export type S5WatchRevocationsWebSocketResponse =
  | { batch: S5RevocationBatch; error?: never }
  | { batch?: never; error: ErrorResponse };`

var s3ClientPath = regexp.MustCompile(`pattern := ("/v1/s2/[^"\n]*\{[^"\n]*")\n\tpath := http\.BuildPath\(pattern, in, http\.WithQueryParams\(\)`)
var s3ClientReply = regexp.MustCompile(`\n\tvar out (\w+Response)\n`)

func main() {
	if err := generate(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("expected an upstream protoc plugin command")
	}
	command := exec.Command(args[0], args[1:]...)
	command.Stdin, command.Stderr = os.Stdin, os.Stderr
	payload, err := command.Output()
	if err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	var response pluginpb.CodeGeneratorResponse
	if err := proto.Unmarshal(payload, &response); err != nil {
		return err
	}
	for _, file := range response.File {
		if err := amend(file); err != nil {
			return err
		}
	}
	payload, err = proto.Marshal(&response)
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(payload)
	return err
}

func amend(file *pluginpb.CodeGeneratorResponse_File) error {
	var substitutions [][2]string
	switch file.GetName() {
	case "evernet/v1/s5_http.pb.go":
		content := strings.ReplaceAll(file.GetContent(), "ctx.BindQuery(&in)", "bindS5Query(ctx, &in)")
		const get = `c.cc.Invoke(ctx, "GET", path, nil, &out, opts...)`
		if strings.Count(content, get) != 2 || len(pageClient.FindAllString(content, -1)) != 1 {
			return fmt.Errorf("unexpected S5 GET client layout")
		}
		file.Content = proto.String(withPageRetry(strings.ReplaceAll(content, get, `invokeRevocations(ctx, c.cc, path, "0", &out, opts...)`)))
		substitutions = [][2]string{
			{"ctx.Bind(&in)", "bindLoginReset(ctx, &in)"},
			{"m := new(S5WatchRevocationsResponse)\n\tif err := x.ClientStream.Recv(m); err != nil {\n\t\treturn nil, err\n\t}\n\treturn m, nil", "return receiveRevocations(x.ClientStream)"},
			{"http.NewServerSentEventServerStream(ctx)", "newRevocationSSEStream(ctx)"},
			{"\t\thttp.Accept(\"text/event-stream\"),\n", ""},
			{
				`stream, err := c.cc.ServerSentEvent(ctx, "GET", path, nil, opts...)`,
				`opts = append(opts, http.Accept("text/event-stream, application/protojson"))` +
					"\n\t" + `stream, err := c.cc.ServerSentEvent(ctx, "GET", path, nil, opts...)`,
			},
		}
	case "evernet/v1/s2_control_plane_http.pb.go":
		for method, validate := range map[string]string{
			"PublishService": "in.Validate()",
			"RequestGrant":   "in.GetAccess().Validate()",
			"ApproveGrant":   "in.GetApproval().GetAccess().Validate()",
		} {
			operation := "http.SetOperation(ctx, OperationS2ControlPlaneService" + method + ")"
			substitutions = append(substitutions, [2]string{operation,
				"if err := " + validate + "; err != nil {\n\t\t\treturn err\n\t\t}\n\t\t" + operation})
		}
		for _, paths := range [][2]string{
			{"/v1/s2/devices/{device_id_b64}", "/v1/s2/devices/{deviceIdB64}"},
			{"/v1/s2/grants/{grant_id}:approve", "/v1/s2/grants/{grantId}:approve"},
			{"/v1/s2/grants/{grant_id}", "/v1/s2/grants/{grantId}"},
			{"/v1/s2/services/{resource_ref}:discover", "/v1/s2/services/{resourceRef}:discover"},
			{"/v1/s2/services/{resource_ref}", "/v1/s2/services/{resourceRef}"},
			{"/v1/s2/services/{resource_ref}/sources", "/v1/s2/services/{resourceRef}/sources"},
			{"/v1/s2/sources/{source_id}", "/v1/s2/sources/{sourceId}"},
			{"/v1/s2/spaces/{space_id}/invites", "/v1/s2/spaces/{spaceId}/invites"},
		} {
			buildPath := fmt.Sprintf("pattern := %q\n\tpath := http.BuildPath(", paths[0])
			substitutions = append(substitutions, [2]string{
				buildPath + "pattern, in, http.WithQueryParams()",
				buildPath + fmt.Sprintf("%q, in, http.WithQueryParams()", paths[1]),
			})
		}
	case "evernet/v1/s2_control_plane.ts":
		for _, name := range []string{"PublishServiceRequest", "RequestGrantRequest", "GrantApproval"} {
			access := regexp.MustCompile(`(export interface ` + name + ` \{\s+)access\?:\s*\|?\s*ServiceAccess\s*\|\s*undefined;`)
			if !access.MatchString(file.GetContent()) {
				return fmt.Errorf("%s: missing access field on %s", file.GetName(), name)
			}
			file.Content = proto.String(access.ReplaceAllString(file.GetContent(), "${1}access: ServiceAccess;"))
		}
		substitutions = [][2]string{
			{"protocol?:\n    | string\n    | undefined;", `protocol: "TCP" | "UDP" | "TCP+UDP";`},
			{"ports?: number[] | undefined;", "ports: number[];"},
		}
	case "evernet/v1/s5.ts":
		substitutions = [][2]string{
			{generatedWSResponse, wireWSResponse},
			{"domain?:\n    | string\n    | undefined;", `domain: "chat" | "file" | "network";`},
			{"export interface UploadDiagnosticBundleRequest {\n}", fmt.Sprintf("export type UploadDiagnosticBundleRequest = Uint8Array;\n\nexport const diagnosticMaxBytes = %d;", limits.DiagnosticMaxBytes)},
		}
	case "evernet/v1/s3_space_http.pb.go":
		return amendS3SpaceHTTP(file)
	case "evernet/v1/s4_file_http.pb.go":
		return amendS4FileHTTP(file)
	case "evernet/v1/s4_file.ts":
		return amendS4FileTypes(file)
	default:
		return nil
	}
	content := file.GetContent()
	for _, substitution := range substitutions {
		before, after := substitution[0], substitution[1]
		if strings.Count(content, before) != 1 {
			return fmt.Errorf("%s: expected exactly one occurrence of %q in upstream output", file.GetName(), before)
		}
		content = strings.Replace(content, before, after, 1)
	}
	file.Content = proto.String(content)
	return nil
}

func amendS3SpaceHTTP(file *pluginpb.CodeGeneratorResponse_File) error {
	content := file.GetContent()
	jsonNames := strings.NewReplacer(
		"{space_id}", "{spaceId}", "{invite_id}", "{inviteId}",
		"{room_id_b64}", "{roomIdB64}", "{mxid_b64}", "{mxidB64}",
		"{departure_id}", "{departureId}",
	)
	paths := s3ClientPath.FindAllStringSubmatch(content, -1)
	replies := s3ClientReply.FindAllStringSubmatch(content, -1)
	const inviteBodyBinding = "ctx.Bind(&in.Options)"
	const inviteClientBody = `c.cc.Invoke(ctx, "POST", path, in.Options, &out, opts...)`
	if len(paths) != 11 || len(replies) != 12 || strings.Count(content, "ctx.BindQuery(&in)") != 12 ||
		strings.Count(content, "http.SetOperation(ctx, OperationS3SpaceService") != 12 ||
		strings.Count(content, inviteBodyBinding) != 1 || strings.Count(content, inviteClientBody) != 1 {
		return fmt.Errorf("%s: unexpected S3 HTTP paths or handler bindings", file.GetName())
	}
	for _, path := range paths {
		content = strings.Replace(content, path[0], strings.Replace(path[0],
			"BuildPath(pattern,", "BuildPath("+jsonNames.Replace(path[1])+",", 1), 1)
	}
	content = strings.Replace(content, inviteBodyBinding, "bindS3SpaceInviteOptions(ctx, &in.Options)", 1)
	content = strings.Replace(content, inviteClientBody, `c.cc.Invoke(ctx, "POST", path, s3InviteOptionsOrEmpty(in.GetOptions()), &out, opts...)`, 1)
	content = strings.ReplaceAll(content, "ctx.BindQuery(&in)", "bindS3SpaceQuery(ctx, &in)")
	content = strings.ReplaceAll(content, "\t\thttp.SetOperation(ctx, OperationS3SpaceService",
		"\t\tif err := validateS3SpaceRequest(&in); err != nil {\n\t\t\treturn err\n\t\t}\n\t\thttp.SetOperation(ctx, OperationS3SpaceService")
	var generated strings.Builder
	generated.WriteString(content)
	for _, reply := range replies {
		fmt.Fprintf(&generated, "\nfunc (m *%s) UnmarshalJSON(data []byte) error {\n\treturn unmarshalHTTPJSON.Unmarshal(data, m)\n}\n", reply[1])
	}
	file.Content = proto.String(generated.String())
	return nil
}

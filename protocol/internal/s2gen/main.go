package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"
)

const generatedWSResponse = `export interface WatchRevocationsWebSocketResponse {
  batch?:
    | RevocationBatch
    | undefined;
  /** Terminal structured error when the connection has already been upgraded. */
  error?: ErrorResponse | undefined;
}`

const wireWSResponse = `export type WatchRevocationsWebSocketResponse =
  | { batch: RevocationBatch; error?: never }
  | { batch?: never; error: ErrorResponse };`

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
	case "evernet/v1/s2_control_plane_http.pb.go":
		substitutions = [][2]string{
			{"http.NewServerSentEventServerStream(ctx)", "newS2RevocationSSEStream(ctx)"},
			{"\t\thttp.Accept(\"text/event-stream\"),\n", ""},
			{
				`stream, err := c.cc.ServerSentEvent(ctx, "GET", path, nil, opts...)`,
				`opts = append(opts, http.Accept("text/event-stream, application/protojson"))` +
					"\n\t" + `stream, err := c.cc.ServerSentEvent(ctx, "GET", path, nil, opts...)`,
			},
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
		substitutions = [][2]string{{generatedWSResponse, wireWSResponse}}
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

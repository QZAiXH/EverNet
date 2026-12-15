package v1

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"unicode/utf8"

	kerrors "github.com/go-kratos/kratos/v3/errors"
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"google.golang.org/protobuf/proto"
)

func (options *S3SpaceInviteOptions) Limits() (maxUses, ttlSeconds uint32, err error) {
	maxUses, ttlSeconds = 1, 604800
	if options != nil && options.MaxUses != nil {
		maxUses = options.GetMaxUses()
	}
	if options != nil && options.TtlSeconds != nil {
		ttlSeconds = options.GetTtlSeconds()
	}
	if maxUses == 0 || maxUses > 100 || ttlSeconds < 600 || ttlSeconds > 2592000 {
		return 0, 0, ErrorReasonInvalidRequest("invalid space invite options")
	}
	return maxUses, ttlSeconds, nil
}

func s3InviteOptionsOrEmpty(options *S3SpaceInviteOptions) *S3SpaceInviteOptions {
	if options == nil {
		return &S3SpaceInviteOptions{}
	}
	return options
}

func bindS3SpaceInviteOptions(ctx khttp.Context, options **S3SpaceInviteOptions) error {
	request := ctx.Request()
	if request.Body == nil || request.Body == http.NoBody ||
		(request.ContentLength == 0 && request.Header.Get("Content-Type") == "") {
		return nil
	}
	return ctx.Bind(options)
}

func bindS3SpaceQuery(ctx khttp.Context, input any) error {
	var parameter string
	switch input.(type) {
	case *UnbindSpaceRoomRequest:
		parameter = "bindingId"
	case *RemoveSpaceMemberRequest:
		parameter = "membershipId"
	}
	raw := ctx.Request().URL.RawQuery
	if parameter == "" {
		if raw != "" {
			return ErrorReasonInvalidRequest("unexpected query parameters")
		}
		return nil
	}
	query, err := url.ParseQuery(raw)
	values := query[parameter]
	if err != nil || len(query) != 1 || len(values) != 1 || values[0] == "" {
		return ErrorReasonInvalidRequest("expected exactly one %s query parameter", parameter)
	}
	return ctx.BindQuery(input)
}

func validateS3SpaceRequest(input any) error {
	switch request := input.(type) {
	case *CreateS3SpaceInviteRequest:
		_, _, err := request.GetOptions().Limits()
		return err
	case *BindSpaceRoomRequest:
		binding := request.GetBinding()
		if binding.GetMatrixRoomId() == "" || binding.GetRoomCreationCredential() == "" || binding.GetCreationReceipt() == "" {
			return ErrorReasonInvalidRequest("room ID, credential and creation receipt are required")
		}
	case *UnbindSpaceRoomRequest:
		if !validS3PathID(request.GetRoomIdB64()) {
			return ErrorReasonInvalidRequest("invalid roomIdB64")
		}
	case *LeaveSpaceRequest:
		if request.GetMembership().GetMembershipId() == "" {
			return ErrorReasonInvalidRequest("membershipId is required")
		}
	case *RemoveSpaceMemberRequest:
		if !validS3PathID(request.GetMxidB64()) {
			return ErrorReasonInvalidRequest("invalid mxidB64")
		}
	case *ConfirmSpaceDepartureRequest:
		proof := request.GetConfirmation()
		if proof.GetMatrixRoomId() == "" || proof.GetBindingId() == "" || proof.GetMembershipId() == "" || proof.GetReceipt() == "" {
			return ErrorReasonInvalidRequest("room ID, binding ID, membership ID and departure receipt are required")
		}
	}
	return nil
}

func validS3PathID(encoded string) bool {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	return err == nil && len(decoded) != 0 && utf8.Valid(decoded) && base64.RawURLEncoding.EncodeToString(decoded) == encoded
}

func LegacyRevocationReason(reason Reason) Reason {
	if reason >= Reason_REASON_SPACE_MEMBERSHIP_REVOKED {
		return Reason_REASON_PERMIT_REVOKED
	}
	return reason
}

func legacyHTTPError(err error, isS3 bool) error {
	if err == nil {
		return nil
	}
	failure := kerrors.FromError(err)
	reason := Reason(Reason_value[failure.Reason])
	if reason > Reason_REASON_SPACE_MEMBERSHIP_REVOKED {
		return ErrorReasonInternal("control plane operation failed")
	}
	if reason == Reason_REASON_SPACE_MEMBERSHIP_REVOKED && !isS3 {
		legacy := kerrors.Clone(failure)
		legacy.Reason = Reason_REASON_PERMIT_REVOKED.String()
		return legacy
	}
	return err
}

func projectLegacyBatch(batch *RevocationBatch) *RevocationBatch {
	for _, event := range batch.GetEvents() {
		if LegacyRevocationReason(event.GetReason()) == event.GetReason() {
			continue
		}
		projected := proto.CloneOf(batch)
		for _, projectedEvent := range projected.GetEvents() {
			if projectedEvent != nil {
				projectedEvent.Reason = LegacyRevocationReason(projectedEvent.GetReason())
			}
		}
		return projected
	}
	return batch
}

func projectLegacySSE(message *WatchRevocationsResponse) *WatchRevocationsResponse {
	if batch := projectLegacyBatch(message.GetBatch()); batch != message.GetBatch() {
		return &WatchRevocationsResponse{Batch: batch}
	}
	return message
}

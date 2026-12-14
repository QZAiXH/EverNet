package verifys3

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	core "github.com/QZAiXH/EverNet/core/go"
	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func matchesS2Status(err error, status int, reason v1.Reason) bool {
	var failure *core.HTTPError
	return errors.As(err, &failure) && failure != nil && failure.Kind == core.HTTPStatus &&
		failure.StatusCode == status && failure.Code == status && failure.Reason == reason.String()
}

func requireS2Status(t *testing.T, step string, err error, status int, reason v1.Reason) {
	t.Helper()
	if matchesS2Status(err, status, reason) {
		t.Logf("%s HTTP=%d reason=%s", step, status, reason)
		return
	}
	var failure *core.HTTPError
	if errors.As(err, &failure) && failure != nil {
		t.Fatalf("%s HTTP=%d wire=%d reason=%s, expected HTTP=%d reason=%s",
			step, failure.StatusCode, failure.Code, safeReason(failure.Reason), status, reason)
	}
	t.Fatalf("%s returned %T, expected HTTP=%d reason=%s", step, err, status, reason)
}

func TestS3JoinFailureWire(t *testing.T) {
	for _, expected := range []struct {
		status int
		reason v1.Reason
	}{
		{http.StatusNotFound, v1.Reason_REASON_SPACE_INVITE_INVALID},
		{http.StatusConflict, v1.Reason_REASON_SPACE_INVITE_EXHAUSTED},
		{http.StatusGone, v1.Reason_REASON_SPACE_INVITE_EXPIRED},
		{http.StatusForbidden, v1.Reason_REASON_FORBIDDEN},
	} {
		t.Run(expected.reason.String(), func(t *testing.T) {
			valid := core.HTTPError{
				Kind: core.HTTPStatus, StatusCode: expected.status, Code: expected.status, Reason: expected.reason.String(),
			}
			wrongStatus, wrongCode, wrongReason, wrongKind := valid, valid, valid, valid
			wrongStatus.StatusCode = http.StatusServiceUnavailable
			wrongCode.Code = http.StatusServiceUnavailable
			wrongReason.Reason = v1.Reason_REASON_UNAVAILABLE.String()
			wrongKind.Kind = core.HTTPInvalidResponse
			var typedNil *core.HTTPError
			for _, tc := range []struct {
				name string
				err  error
				want bool
			}{
				{"exact", &valid, true},
				{"wrapped", fmt.Errorf("join: %w", &valid), true},
				{"transport_status", &wrongStatus, false},
				{"wire_code", &wrongCode, false},
				{"wire_reason", &wrongReason, false},
				{"response_kind", &wrongKind, false},
				{"network", &core.HTTPError{Kind: core.HTTPNetwork}, false},
				{"nil", nil, false},
				{"typed_nil", typedNil, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if got := matchesS2Status(tc.err, expected.status, expected.reason); got != tc.want {
						t.Errorf("classified=%t want=%t", got, tc.want)
					}
				})
			}
		})
	}
}

func validLegacyInviteDefault(legacy *v1.CreateSpaceInviteResponse, listed *v1.S3SpaceInvite, before, after time.Time) bool {
	created, expires, responseExpiry := listed.GetCreatedAt(), listed.GetExpiresAt(), legacy.GetExpiresAt()
	if !created.IsValid() || !expires.IsValid() || !responseExpiry.IsValid() {
		return false
	}
	createdAt, expiresAt := created.AsTime(), expires.AsTime()
	return legacy.GetCode() != "" && legacy.GetMaxUses() == 1 &&
		listed.GetInviteId() != "" && listed.GetMaxUses() == 1 && listed.GetUsedCount() == 0 &&
		listed.GetStatus() == v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_ACTIVE &&
		!createdAt.Before(before) && !createdAt.After(after) &&
		expiresAt.Equal(responseExpiry.AsTime()) && expiresAt.Sub(createdAt) == 600*time.Second
}

func TestS3LegacyInviteExpiry(t *testing.T) {
	serverCreated := time.Unix(1_800_000_000, 0).UTC().Add(-500 * time.Microsecond)
	serverExpires := serverCreated.Add(600 * time.Second)
	before, after := serverCreated.Add(-time.Microsecond), serverCreated.Add(time.Microsecond)
	created, expires := timestamppb.New(serverCreated), timestamppb.New(serverExpires)
	tooEarly, tooLate := timestamppb.New(serverExpires.Add(-time.Microsecond)), timestamppb.New(serverExpires.Add(time.Microsecond))
	staleCreated := timestamppb.New(before.Add(-time.Microsecond))
	staleExpiry := timestamppb.New(staleCreated.AsTime().Add(600 * time.Second))
	for _, tc := range []struct {
		name           string
		created        *timestamppb.Timestamp
		listedExpiry   *timestamppb.Timestamp
		responseExpiry *timestamppb.Timestamp
		want           bool
	}{
		{"cross_second", created, expires, expires, true},
		{"one_microsecond_short", created, tooEarly, tooEarly, false},
		{"one_microsecond_long", created, tooLate, tooLate, false},
		{"different_expiries", created, expires, tooLate, false},
		{"missing_creation", nil, expires, expires, false},
		{"missing_listed_expiry", created, nil, expires, false},
		{"missing_response_expiry", created, expires, nil, false},
		{"stale_creation_with_exact_ttl", staleCreated, staleExpiry, staleExpiry, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacy := &v1.CreateSpaceInviteResponse{Code: "fixture-code", MaxUses: 1, ExpiresAt: tc.responseExpiry}
			listed := &v1.S3SpaceInvite{
				InviteId: "fixture-id", CreatedAt: tc.created, ExpiresAt: tc.listedExpiry, MaxUses: 1,
				Status: v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_ACTIVE,
			}
			if got := validLegacyInviteDefault(legacy, listed, before, after); got != tc.want {
				t.Errorf("valid legacy invite=%t, want %t", got, tc.want)
			}
		})
	}
}

func assertInviteCompatibility(t *testing.T, owner, partner, guest *device, space string) {
	t.Helper()
	ctx := owner.test.ctx
	modern := value(t, "create default S3 invite", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	check(t, modern.Code != "" && modern.InviteID != "" && modern.MaxUses == 1 &&
		modern.ExpiresAt.Sub(modern.CreatedAt) == 7*24*time.Hour, "new invite did not default to one use and seven days")

	before, err := owner.control.ListSpaceInvites(ctx, space)
	require(t, "list invites before legacy creation", err)
	prior := before.GetInvites()
	check(t, len(prior) == 1 && prior[0].GetInviteId() == modern.InviteID &&
		!strings.Contains(prior[0].String(), modern.Code), "space did not contain only the private S3 invite before legacy creation")
	legacy, err := owner.control.CreateSpaceInvite(ctx, space, &v1.SpaceInviteOptions{})
	require(t, "create invite through v0.3-compatible API", err)
	listInvites := func(step string) []*v1.S3SpaceInvite {
		t.Helper()
		list, err := owner.control.ListSpaceInvites(ctx, space)
		require(t, step, err)
		for _, item := range list.GetInvites() {
			check(t, item.GetInviteId() != "" && !strings.Contains(item.String(), legacy.GetCode()) &&
				!strings.Contains(item.String(), modern.Code), "invite list exposed a code or omitted its stable ID")
		}
		return list.GetInvites()
	}
	added := listInvites("list invites immediately after legacy creation")
	check(t, len(added) == 2, "legacy creation did not add exactly one invite")
	listedLegacy, listedModern := added[0], added[1]
	if listedLegacy.GetInviteId() == modern.InviteID {
		listedLegacy, listedModern = listedModern, listedLegacy
	}
	check(t, listedModern.GetInviteId() == modern.InviteID && listedLegacy.GetInviteId() != modern.InviteID,
		"legacy creation did not add a distinct invite ID")

	minimum, maximum, zero, short, long, tooMany := uint32(600), uint32(2592000), uint32(0), uint32(599), uint32(2592001), uint32(101)
	createBoundaryInvite := func(interval uint32) core.S3CreatedSpaceInvite {
		t.Helper()
		boundary := value(t, "create invite at allowed TTL boundary",
			owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, &v1.S3SpaceInviteOptions{TtlSeconds: &interval}))
		check(t, boundary.ExpiresAt.Sub(boundary.CreatedAt) == time.Duration(interval)*time.Second, "invite TTL was not stored at the exact boundary")
		return boundary
	}
	minimumInvite := createBoundaryInvite(minimum)
	check(t, validLegacyInviteDefault(legacy, listedLegacy, modern.CreatedAt, minimumInvite.CreatedAt),
		"old invite was not a fresh one-use invite with matching expiry exactly 600 seconds after creation")
	createBoundaryInvite(maximum)
	for _, options := range []*v1.S3SpaceInviteOptions{
		{TtlSeconds: &zero}, {TtlSeconds: &short}, {TtlSeconds: &long}, {MaxUses: &zero}, {MaxUses: &tooMany},
	} {
		failed := owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, options)
		rejected(t, "create out-of-range S3 invite", owner.session, failed, "REASON_INVALID_REQUEST")
	}
	assertList := func(want v1.S3SpaceInviteStatus) {
		t.Helper()
		foundOld, foundNew := false, false
		for _, item := range listInvites("list both invite generations") {
			if item.GetInviteId() == modern.InviteID && item.GetStatus() == want {
				foundNew = true
			}
			if item.GetInviteId() == listedLegacy.GetInviteId() &&
				item.GetExpiresAt().AsTime().Equal(legacy.GetExpiresAt().AsTime()) && item.GetMaxUses() == 1 {
				foundOld = true
			}
		}
		check(t, foundOld && foundNew, "list did not retain both old and new invite metadata and the expected status")
	}
	assertList(v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_ACTIVE)
	revoked := value(t, "create an independent revocation fixture", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	value(t, "revoke S3 invite", owner.chat.RevokeSpaceInvite(ctx, owner.session, space, revoked.InviteID))
	value(t, "repeat revocation by the same invite ID", owner.chat.RevokeSpaceInvite(ctx, owner.session, space, revoked.InviteID))
	_, err = guest.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: revoked.Code})
	requireS2Status(t, "join with revoked code", err, http.StatusNotFound, v1.Reason_REASON_SPACE_INVITE_INVALID)
	expired := value(t, "create an independent expiration fixture", owner.chat.CreateS3SpaceInvite(ctx, owner.session, space, nil))
	const expireOne = "UPDATE space_invites SET expires_at = now() - interval '1 second' WHERE invite_id = :'fixture_invite' RETURNING 1;"
	expiredRows := owner.test.live.psql(t, ctx, expireOne, "fixture_invite="+expired.InviteID)
	check(t, expiredRows == "1", "expiration fixture did not update exactly one invite")
	_, err = guest.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: expired.Code})
	requireS2Status(t, "join with expired code", err, http.StatusGone, v1.Reason_REASON_SPACE_INVITE_EXPIRED)
	joined, err := partner.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: legacy.GetCode()})
	require(t, "join through the original endpoint with a legacy invitation", err)
	check(t, joined.GetSpace().GetSpaceId() == space, "legacy invitation admitted the partner to another space")
	_, err = guest.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: legacy.GetCode()})
	requireS2Status(t, "join with exhausted code", err, http.StatusConflict, v1.Reason_REASON_SPACE_INVITE_EXHAUSTED)
	joined, err = guest.control.JoinSpace(ctx, &v1.JoinSpaceRequest{Code: modern.Code})
	require(t, "join through the original endpoint with a seven-day invitation", err)
	check(t, joined.GetSpace().GetSpaceId() == space, "seven-day invitation admitted the guest to another space")
	assertList(v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_EXHAUSTED)
	list, err := owner.control.ListSpaceInvites(ctx, space)
	require(t, "list revoked invitation by stable ID", err)
	found := false
	for _, item := range list.GetInvites() {
		check(t, !strings.Contains(item.String(), revoked.Code), "invite list exposed the revoked code")
		found = found || item.GetInviteId() == revoked.InviteID && item.GetStatus() == v1.S3SpaceInviteStatus_S3_SPACE_INVITE_STATUS_REVOKED
	}
	check(t, found, "revoked invite disappeared or did not retain its status")
}

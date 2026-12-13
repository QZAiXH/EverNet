package core

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const s3SpacesPath = "/v1/s2/spaces/"
const maxS3SpaceListBytes = 8 * 1024 * 1024
const maxS3DepartureListBytes = 4 * 1024 * 1024

func spaceInviteCode(link string) (string, error) {
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != "evernet" || parsed.Host != "space-invite" ||
		parsed.User != nil || parsed.Path != "" || strings.Contains(link, "#") {
		return "", errInvalidS3Input
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil || len(query) != 2 || len(query["v"]) != 1 || query.Get("v") != "1" ||
		len(query["code"]) != 1 || !validS2Ref(query.Get("code")) {
		return "", errInvalidS3Input
	}
	return query.Get("code"), nil
}

func validS3Segment(value string) bool {
	return len(value) <= 128 && (validS2Ref(value) ||
		(value != "." && value != ".." && validS2Ref(strings.ReplaceAll(value, ".", "_"))))
}

func validS3MatrixID(value string, prefix byte) bool {
	if len(value) < 2 || len(value) > 1024 || value[0] != prefix || !utf8.ValidString(value) ||
		strings.IndexFunc(value, func(char rune) bool { return unicode.IsControl(char) || unicode.IsSpace(char) }) >= 0 {
		return false
	}
	return prefix != '$' || (len(value) <= 255 && !strings.ContainsAny(value, "/\\%?#"))
}

func (client *S2Client) CreateS3SpaceInvite(ctx context.Context, spaceID string, options *v1.S3SpaceInviteOptions) (*v1.CreateS3SpaceInviteResponse, error) {
	result := new(v1.CreateS3SpaceInviteResponse)
	if !validS3Segment(spaceID) {
		return result, errInvalidS3Input
	}
	if _, _, err := options.Limits(); err != nil {
		return result, errInvalidS3Input
	}
	if options == nil {
		options = new(v1.S3SpaceInviteOptions)
	}
	return result, client.signed(ctx, http.MethodPost, s3SpacesPath+spaceID+"/invites:create", options, result)
}

func (client *S2Client) ListSpaceInvites(ctx context.Context, spaceID string) (*v1.ListSpaceInvitesResponse, error) {
	result := new(v1.ListSpaceInvitesResponse)
	if !validS3Segment(spaceID) {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodGet, s3SpacesPath+spaceID+"/invites", nil, result)
}

func (client *S2Client) RevokeSpaceInvite(ctx context.Context, spaceID, inviteID string) error {
	if !validS3Segment(spaceID) || !validS3Segment(inviteID) {
		return errInvalidS3Input
	}
	return client.signed(ctx, http.MethodDelete, s3SpacesPath+spaceID+"/invites/"+inviteID, nil, &v1.RevokeSpaceInviteResponse{})
}

func (client *S2Client) ListSpaceMembers(ctx context.Context, spaceID string) (*v1.ListSpaceMembersResponse, error) {
	result := new(v1.ListSpaceMembersResponse)
	if !validS3Segment(spaceID) {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodGet, s3SpacesPath+spaceID+"/members", nil, result)
}

func (client *S2Client) ListSpaceRooms(ctx context.Context, spaceID string) (*v1.ListSpaceRoomsResponse, error) {
	result := new(v1.ListSpaceRoomsResponse)
	if !validS3Segment(spaceID) {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodGet, s3SpacesPath+spaceID+"/rooms", nil, result)
}

func (client *S2Client) prepareSpaceRoom(ctx context.Context, spaceID string) (*v1.PrepareSpaceRoomResponse, error) {
	result := new(v1.PrepareSpaceRoomResponse)
	if !validS3Segment(spaceID) {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, s3SpacesPath+spaceID+"/rooms:prepare", nil, result)
}

func (client *S2Client) bindSpaceRoom(ctx context.Context, spaceID string, binding *v1.SpaceRoomBinding) (*v1.BindSpaceRoomResponse, error) {
	result := new(v1.BindSpaceRoomResponse)
	if !validS3Segment(spaceID) || !validS3MatrixID(binding.GetMatrixRoomId(), '!') ||
		binding.GetRoomCreationCredential() == "" || binding.GetCreationReceipt() == "" {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, s3SpacesPath+spaceID+"/rooms", binding, result)
}

func (client *S2Client) UnbindSpaceRoom(ctx context.Context, spaceID, roomID, bindingID string) error {
	if !validS3Segment(spaceID) || !validS3MatrixID(roomID, '!') || !validS3Segment(bindingID) {
		return errInvalidS3Input
	}
	path := s3SpacesPath + spaceID + "/rooms/" + s2Base64([]byte(roomID))
	return client.signed(ctx, http.MethodDelete, s2Query(path, url.Values{"bindingId": {bindingID}}), nil, &v1.UnbindSpaceRoomResponse{})
}

func (client *S2Client) LeaveSpace(ctx context.Context, spaceID, membershipID string) (*v1.SpaceDeparture, error) {
	if !validS3Segment(spaceID) || !validS3Segment(membershipID) {
		return nil, errInvalidS3Input
	}
	var result v1.LeaveSpaceResponse
	err := client.signed(ctx, http.MethodPost, s3SpacesPath+spaceID+":leave", &v1.SpaceMembershipTarget{MembershipId: membershipID}, &result)
	return result.GetDeparture(), err
}

func (client *S2Client) RemoveSpaceMember(ctx context.Context, spaceID, mxid, membershipID string) (*v1.SpaceDeparture, error) {
	if !validS3Segment(spaceID) || !validS3MatrixID(mxid, '@') || !validS3Segment(membershipID) {
		return nil, errInvalidS3Input
	}
	var result v1.RemoveSpaceMemberResponse
	path := s3SpacesPath + spaceID + "/members/" + s2Base64([]byte(mxid))
	err := client.signed(ctx, http.MethodDelete, s2Query(path, url.Values{"membershipId": {membershipID}}), nil, &result)
	return result.GetDeparture(), err
}

func (client *S2Client) ListSpaceDepartures(ctx context.Context) (*v1.ListSpaceDeparturesResponse, error) {
	result := new(v1.ListSpaceDeparturesResponse)
	return result, client.signed(ctx, http.MethodGet, "/v1/s2/spaceDepartures", nil, result)
}

func (client *S2Client) confirmSpaceDeparture(ctx context.Context, spaceID, departureID string, proof *v1.SpaceDepartureConfirmation) (*v1.SpaceDeparture, error) {
	if !validS3Segment(spaceID) || !validS3Segment(departureID) ||
		!validS3MatrixID(proof.GetMatrixRoomId(), '!') || !validS3Segment(proof.GetMembershipId()) ||
		!validS3Segment(proof.GetBindingId()) || proof.GetReceipt() == "" {
		return nil, errInvalidS3Input
	}
	var result v1.ConfirmSpaceDepartureResponse
	path := s3SpacesPath + spaceID + "/departures/" + departureID + ":confirm"
	err := client.signed(ctx, http.MethodPost, path, proof, &result)
	return result.GetDeparture(), err
}

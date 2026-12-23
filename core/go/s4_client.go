package core

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

const s4FileContentsPath = "/v1/s4/fileContents"

func (client *S2Client) BindFileEncryptionKey(ctx context.Context, binding *v1.S4FileEncryptionKeyBinding) (*v1.BindFileEncryptionKeyResponse, error) {
	result := new(v1.BindFileEncryptionKeyResponse)
	if binding == nil || !validS2Ref(binding.GetDeviceRef()) || binding.GetDeviceAgePub() == "" {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, "/v1/s4/deviceFileEncryptionKeys", &v1.BindFileEncryptionKeyRequest{Binding: binding}, result)
}

func (client *S2Client) GetDeviceFileEncryptionKey(ctx context.Context, deviceRef string) (*v1.GetDeviceFileEncryptionKeyResponse, error) {
	result := new(v1.GetDeviceFileEncryptionKeyResponse)
	if !validS2Ref(deviceRef) {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodGet, "/v1/s4/deviceFileEncryptionKeys/"+url.PathEscape(deviceRef), nil, result)
}

func (client *S2Client) RegisterFileContent(ctx context.Context, content *v1.S4FileContent) (*v1.RegisterFileContentResponse, error) {
	result := new(v1.RegisterFileContentResponse)
	if content == nil || len(content.GetContentId()) != 64 || len(content.GetPiecesRoot()) == 0 || content.GetCiphertextSize() == 0 {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, s4FileContentsPath, &v1.RegisterFileContentRequest{Content: content}, result)
}

func (client *S2Client) CreateSeederChallenge(ctx context.Context, contentID string, claimedBlockIndex *uint64) (*v1.CreateSeederChallengeResponse, error) {
	result := new(v1.CreateSeederChallengeResponse)
	if len(contentID) != 64 {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, "/v1/s4/seederChallenges", &v1.CreateSeederChallengeRequest{ContentId: contentID, ClaimedBlockIndex: claimedBlockIndex}, result)
}

func validS4DirectAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	number, portErr := strconv.ParseUint(port, 10, 16)
	return len(address) <= 512 && utf8.ValidString(address) && err == nil && host != "" && portErr == nil && number > 0 &&
		!strings.ContainsAny(host, `/\@?#`) && !strings.ContainsFunc(host, unicode.IsSpace) && !strings.ContainsFunc(host, unicode.IsControl)
}

// ValidateS4SeederEndpoints checks the complete set advertised by a seeder.
func ValidateS4SeederEndpoints(ep *v1.S4SeederEndpoints) error {
	if ep.GetDirectAddress() == "" && ep.GetOverlayAddress() == "" {
		return errInvalidS3Input
	}
	if ep.DirectAddress != "" {
		if !validS4DirectAddress(ep.DirectAddress) {
			return errInvalidS3Input
		}
		if _, err := S4PinnedTLSConfig(ep.DirectSpkiSha256); err != nil {
			return errInvalidS3Input
		}
	}
	if ep.OverlayAddress != "" {
		if _, err := overlayAddress(ep.OverlayAddress); err != nil {
			return errInvalidS3Input
		}
	}
	return nil
}

func (client *S2Client) RegisterSeeder(ctx context.Context, request *v1.RegisterSeederRequest) (*v1.RegisterSeederResponse, error) {
	result := new(v1.RegisterSeederResponse)
	if request == nil || len(request.GetContentId()) != 64 || request.GetProof() == nil || ValidateS4SeederEndpoints(request.GetEndpoints()) != nil {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, "/v1/s4/seeders", request, result)
}

func (client *S2Client) RenewSeeder(ctx context.Context, seederID string, proof *v1.S4SeederProof) (*v1.RenewSeederResponse, error) {
	result := new(v1.RenewSeederResponse)
	if !validS2Ref(seederID) || proof == nil {
		return result, errInvalidS3Input
	}
	path := "/v1/s4/seeders/" + url.PathEscape(seederID) + ":renew"
	return result, client.signed(ctx, http.MethodPost, path, &v1.RenewSeederRequest{SeederId: seederID, Proof: proof}, result)
}

func (client *S2Client) UnregisterSeeder(ctx context.Context, seederID string) error {
	if !validS2Ref(seederID) {
		return errInvalidS3Input
	}
	return client.signed(ctx, http.MethodDelete, "/v1/s4/seeders/"+url.PathEscape(seederID), nil, &v1.UnregisterSeederResponse{})
}

func (client *S2Client) DiscoverFileSeeders(ctx context.Context, request *v1.DiscoverFileSeedersRequest) (*v1.DiscoverFileSeedersResponse, error) {
	result := new(v1.DiscoverFileSeedersResponse)
	if request == nil || len(request.GetContentId()) != 64 || strings.TrimSpace(request.GetFilePermit()) == "" {
		return result, errInvalidS3Input
	}
	return result, client.signed(ctx, http.MethodPost, "/v1/s4/seeders:discover", request, result)
}

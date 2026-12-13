package core

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
)

var errInvalidS2Reference = errors.New("invalid S2 reference")

const preparedServiceCloseLifetime = 25 * time.Second

func (client *S2Client) PermitSigningKeys(ctx context.Context) (*PermitKeys, error) {
	var result v1.GetPermitSigningKeysResponse
	if err := client.do(ctx, http.MethodGet, "/v1/s2/permitSigningKeys", nil, &result, nil); err != nil {
		return nil, err
	}
	return newPermitKeys(&result)
}

func (client *S2Client) RevokeDevice(ctx context.Context, deviceID string) error {
	if deviceID == "" {
		return errInvalidS2Reference
	}
	return client.signed(ctx, http.MethodDelete, "/v1/s2/devices/"+s2Base64([]byte(deviceID)), nil, &v1.RevokeDeviceResponse{})
}

func (client *S2Client) ListSpaces(ctx context.Context) (*v1.ListSpacesResponse, error) {
	result := new(v1.ListSpacesResponse)
	return result, client.signed(ctx, http.MethodGet, "/v1/s2/spaces", nil, result)
}

func (client *S2Client) CreateSpace(ctx context.Context, input *v1.CreateSpaceRequest) (*v1.CreateSpaceResponse, error) {
	result := new(v1.CreateSpaceResponse)
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/spaces", input, result)
}

func (client *S2Client) CreateSpaceInvite(ctx context.Context, spaceID string, options *v1.SpaceInviteOptions) (*v1.CreateSpaceInviteResponse, error) {
	if !validS2Ref(spaceID) {
		return nil, errInvalidS2Reference
	}
	if options == nil {
		options = new(v1.SpaceInviteOptions)
	}
	result := new(v1.CreateSpaceInviteResponse)
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/spaces/"+spaceID+"/invites", options, result)
}

func (client *S2Client) JoinSpace(ctx context.Context, input *v1.JoinSpaceRequest) (*v1.JoinSpaceResponse, error) {
	result := new(v1.JoinSpaceResponse)
	if input != nil && strings.Contains(input.GetCode(), "://") {
		code, err := spaceInviteCode(input.GetCode())
		if err != nil {
			return result, err
		}
		input = &v1.JoinSpaceRequest{Code: code}
	}
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/spaces:join", input, result)
}

func (client *S2Client) PublishService(ctx context.Context, input *v1.PublishServiceRequest) (*v1.PublishServiceResponse, error) {
	result := new(v1.PublishServiceResponse)
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/services", input, result)
}

func (client *S2Client) ListServices(ctx context.Context, spaceID string) (*v1.ListServicesResponse, error) {
	path := "/v1/s2/services"
	if spaceID != "" {
		path = s2Query(path, url.Values{"spaceId": {spaceID}})
	}
	result := new(v1.ListServicesResponse)
	return result, client.signed(ctx, http.MethodGet, path, nil, result)
}

func (client *S2Client) CloseService(ctx context.Context, resource string) error {
	if !validS2Ref(resource) {
		return errInvalidS2Reference
	}
	return client.signed(ctx, http.MethodDelete, "/v1/s2/services/"+resource, nil, &v1.CloseServiceResponse{})
}

func (client *S2Client) PrepareServiceClosures(ctx context.Context, deviceRef string, resources []string) (func() error, error) {
	if !validS2Ref(deviceRef) {
		return nil, errInvalidS2Reference
	}
	lifetime, cancel := context.WithTimeout(ctx, preparedServiceCloseLifetime)
	preparation, finish := context.WithTimeout(lifetime, client.plane.timeout)
	defer finish()
	device, err := client.registeredDevice(preparation, deviceRef)
	if err != nil {
		cancel()
		return nil, err
	}
	var requests []*http.Request
	var failures []error
	for _, resource := range resources {
		if err := preparation.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		if !validS2Ref(resource) {
			failures = append(failures, errInvalidS2Reference)
			continue
		}
		request, err := client.newRequest(preparation, http.MethodDelete, "/v1/s2/services/"+resource, nil, "application/protojson", device)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		requests = append(requests, request.WithContext(lifetime))
	}
	if len(requests) == 0 {
		cancel()
		return nil, errors.Join(failures...)
	}
	var once sync.Once
	stopDiscard := context.AfterFunc(lifetime, func() {
		once.Do(func() { requests = nil })
	})
	return func() error {
		var pending []*http.Request
		once.Do(func() { pending, requests = requests, nil })
		if err := lifetime.Err(); err != nil {
			return err
		}
		if len(pending) == 0 {
			return errors.New("prepared S2 service closures already used")
		}
		defer cancel()
		defer stopDiscard()
		sendCtx, finish := context.WithTimeout(lifetime, client.plane.timeout)
		defer finish()
		results := make([]error, len(pending))
		var sends sync.WaitGroup
		for index, request := range pending {
			sends.Go(func() {
				results[index] = client.doRequest(request.WithContext(sendCtx), &v1.CloseServiceResponse{}, device)
			})
		}
		sends.Wait()
		return errors.Join(results...)
	}, errors.Join(failures...)
}

func (client *S2Client) CreateSource(ctx context.Context, resource string, scope *v1.SourceScope) (*v1.CreateSourceResponse, error) {
	if !validS2Ref(resource) || scope == nil {
		return nil, errInvalidS2Reference
	}
	result := new(v1.CreateSourceResponse)
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/services/"+resource+"/sources", scope, result)
}

func (client *S2Client) RevokeSource(ctx context.Context, sourceID string) error {
	if !validS2Ref(sourceID) {
		return errInvalidS2Reference
	}
	return client.signed(ctx, http.MethodDelete, "/v1/s2/sources/"+sourceID, nil, &v1.RevokeSourceResponse{})
}

func (client *S2Client) RequestGrant(ctx context.Context, input *v1.RequestGrantRequest) (*v1.RequestGrantResponse, error) {
	result := new(v1.RequestGrantResponse)
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/grants", input, result)
}

func (client *S2Client) ListGrants(ctx context.Context, resource string) (*v1.ListGrantsResponse, error) {
	path := "/v1/s2/grants"
	if resource != "" {
		path = s2Query(path, url.Values{"resourceRef": {resource}})
	}
	result := new(v1.ListGrantsResponse)
	return result, client.signed(ctx, http.MethodGet, path, nil, result)
}

func (client *S2Client) ApproveGrant(ctx context.Context, grantID string, approval *v1.GrantApproval) (*v1.ApproveGrantResponse, error) {
	if !validS2Ref(grantID) || approval == nil {
		return nil, errInvalidS2Reference
	}
	result := new(v1.ApproveGrantResponse)
	return result, client.signed(ctx, http.MethodPost, "/v1/s2/grants/"+grantID+":approve", approval, result)
}

func (client *S2Client) RevokeGrant(ctx context.Context, grantID string) error {
	if !validS2Ref(grantID) {
		return errInvalidS2Reference
	}
	return client.signed(ctx, http.MethodDelete, "/v1/s2/grants/"+grantID, nil, &v1.RevokeGrantResponse{})
}

func (client *S2Client) IssuePermit(ctx context.Context, grantID string) (string, error) {
	if !validS2Ref(grantID) {
		return "", errInvalidS2Reference
	}
	var result v1.IssuePermitResponse
	err := client.signed(ctx, http.MethodPost, "/v1/s2/permits", &v1.IssuePermitRequest{GrantId: grantID}, &result)
	return result.GetPermit(), err
}

func (client *S2Client) DiscoverService(ctx context.Context, resource, grantID string) (*v1.DiscoverServiceResponse, error) {
	if !validS2Ref(resource) || !validS2Ref(grantID) {
		return nil, errInvalidS2Reference
	}
	path := s2Query("/v1/s2/services/"+resource+":discover", url.Values{"grantId": {grantID}})
	result := new(v1.DiscoverServiceResponse)
	return result, client.signed(ctx, http.MethodGet, path, nil, result)
}

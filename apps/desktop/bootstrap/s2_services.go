package bootstrap

import (
	"time"

	v1 "github.com/QZAiXH/EverNet/protocol/gen/go/evernet/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type S2Space struct {
	SpaceID        string `json:"spaceId"`
	Name           string `json:"name"`
	MatrixSpaceRef string `json:"matrixSpaceRef,omitempty"`
}

type S2SpaceInviteOptions struct {
	MaxUses    *uint32 `json:"maxUses"`
	TTLSeconds *uint32 `json:"ttlSeconds"`
}

type S2SpaceInvite struct {
	Code      string `json:"code"`
	ExpiresAt string `json:"expiresAt"`
	MaxUses   uint32 `json:"maxUses"`
}

type S2SourceScope struct {
	Kind             string `json:"kind"`
	SpaceID          string `json:"spaceId,omitempty"`
	VisitorDeviceRef string `json:"visitorDeviceRef,omitempty"`
}

type S2Source struct {
	S2SourceScope
	SourceID    string `json:"sourceId"`
	ResourceRef string `json:"resourceRef"`
}

type S2Service struct {
	Access            *v1.ServiceAccess `json:"access,omitempty"`
	ResourceRef       string            `json:"resourceRef"`
	Name              string            `json:"name"`
	ProviderDeviceRef string            `json:"providerDeviceRef"`
	Sources           []S2Source        `json:"sources"`
}

type S2Grant struct {
	Access           *v1.ServiceAccess `json:"access,omitempty"`
	GrantID          string            `json:"grantId"`
	SourceID         string            `json:"sourceId"`
	ResourceRef      string            `json:"resourceRef"`
	VisitorDeviceRef string            `json:"visitorDeviceRef"`
	State            string            `json:"state"`
	HardExp          string            `json:"hardExp,omitempty"`
}

func spaceView(space *v1.Space) S2Space {
	return S2Space{SpaceID: space.GetSpaceId(), Name: space.GetName(), MatrixSpaceRef: space.GetMatrixSpaceRef()}
}

func sourceView(source *v1.Source) S2Source {
	view := S2Source{SourceID: source.GetSourceId(), ResourceRef: source.GetResourceRef()}
	switch scope := source.GetScope().GetScope().(type) {
	case *v1.SourceScope_SpaceId:
		view.S2SourceScope = S2SourceScope{Kind: "space_service", SpaceID: scope.SpaceId}
	case *v1.SourceScope_VisitorDeviceRef:
		view.S2SourceScope = S2SourceScope{Kind: "direct_share", VisitorDeviceRef: scope.VisitorDeviceRef}
	}
	return view
}

func serviceView(service *v1.Service, sources []*v1.Source) S2Service {
	view := S2Service{
		Access:      service.GetAccess(),
		ResourceRef: service.GetResourceRef(), Name: service.GetName(), ProviderDeviceRef: service.GetProviderDeviceRef(),
		Sources: make([]S2Source, 0, len(sources)),
	}
	for _, source := range sources {
		view.Sources = append(view.Sources, sourceView(source))
	}
	return view
}

func grantView(grant *v1.Grant) (S2Grant, error) {
	view := S2Grant{
		Access:  grant.GetAccess(),
		GrantID: grant.GetGrantId(), SourceID: grant.GetSourceId(), ResourceRef: grant.GetResourceRef(),
		VisitorDeviceRef: grant.GetVisitorDeviceRef(),
	}
	switch grant.GetState() {
	case v1.GrantState_GRANT_STATE_PENDING:
		view.State = "pending"
	case v1.GrantState_GRANT_STATE_APPROVED:
		view.State = "approved"
	case v1.GrantState_GRANT_STATE_REVOKED:
		view.State = "revoked"
	case v1.GrantState_GRANT_STATE_EXPIRED:
		view.State = "expired"
	default:
		return S2Grant{}, s2Failure(v1.Reason_REASON_UNAVAILABLE)
	}
	if timestamp := grant.GetHardExp(); timestamp != nil {
		if err := timestamp.CheckValid(); err != nil {
			return S2Grant{}, err
		}
		view.HardExp = timestamp.AsTime().Format(time.RFC3339Nano)
	} else if view.State == "approved" || view.State == "expired" {
		return S2Grant{}, s2Failure(v1.Reason_REASON_UNAVAILABLE)
	}
	return view, nil
}

func (b *BootstrapBridge) ListSpaces() S2Result[[]S2Space] {
	return s2Call(b, true, func(session *s2Session) ([]S2Space, error) {
		reply, err := session.client.ListSpaces(session.ctx)
		spaces := make([]S2Space, 0, len(reply.GetSpaces()))
		for _, space := range reply.GetSpaces() {
			spaces = append(spaces, spaceView(space))
		}
		return spaces, err
	})
}

func (b *BootstrapBridge) CreateSpace(name string) S2Result[S2Space] {
	return s2Call(b, true, func(session *s2Session) (S2Space, error) {
		reply, err := session.client.CreateSpace(session.ctx, &v1.CreateSpaceRequest{Name: name})
		return spaceView(reply.GetSpace()), err
	})
}

func (b *BootstrapBridge) CreateSpaceInvite(spaceID string, input *S2SpaceInviteOptions) S2Result[S2SpaceInvite] {
	return s2Call(b, true, func(session *s2Session) (S2SpaceInvite, error) {
		options := &v1.SpaceInviteOptions{}
		if input != nil {
			options.MaxUses, options.TtlSeconds = input.MaxUses, input.TTLSeconds
		}
		reply, err := session.client.CreateSpaceInvite(session.ctx, spaceID, options)
		if err != nil {
			return S2SpaceInvite{}, err
		}
		if err := reply.GetExpiresAt().CheckValid(); err != nil {
			return S2SpaceInvite{}, err
		}
		return S2SpaceInvite{
			Code: reply.GetCode(), ExpiresAt: reply.GetExpiresAt().AsTime().Format(time.RFC3339Nano), MaxUses: reply.GetMaxUses(),
		}, nil
	})
}

func (b *BootstrapBridge) JoinSpace(code string) S2Result[S2Space] {
	return s2Call(b, true, func(session *s2Session) (S2Space, error) {
		reply, err := session.client.JoinSpace(session.ctx, &v1.JoinSpaceRequest{Code: code})
		return spaceView(reply.GetSpace()), err
	})
}

func (b *BootstrapBridge) ListServices(spaceID string) S2Result[[]S2Service] {
	return s2Call(b, true, func(session *s2Session) ([]S2Service, error) {
		reply, err := session.client.ListServices(session.ctx, spaceID)
		services := make([]S2Service, 0, len(reply.GetServices()))
		for _, listing := range reply.GetServices() {
			services = append(services, serviceView(listing.GetService(), listing.GetSources()))
		}
		return services, err
	})
}

func (b *BootstrapBridge) CreateSource(resourceRef string, input S2SourceScope) S2Result[S2Source] {
	return s2Call(b, true, func(session *s2Session) (S2Source, error) {
		scope := &v1.SourceScope{}
		switch {
		case input.Kind == "space_service" && input.SpaceID != "" && input.VisitorDeviceRef == "":
			scope.Scope = &v1.SourceScope_SpaceId{SpaceId: input.SpaceID}
		case input.Kind == "direct_share" && input.VisitorDeviceRef != "" && input.SpaceID == "":
			scope.Scope = &v1.SourceScope_VisitorDeviceRef{VisitorDeviceRef: input.VisitorDeviceRef}
		default:
			return S2Source{}, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
		}
		reply, err := session.client.CreateSource(session.ctx, resourceRef, scope)
		return sourceView(reply.GetSource()), err
	})
}

func (b *BootstrapBridge) RevokeSource(sourceID string) S2Result[any] {
	return s2Call(b, true, func(session *s2Session) (any, error) {
		return nil, session.client.RevokeSource(session.ctx, sourceID)
	})
}

func (b *BootstrapBridge) ListGrants(resourceRef string) S2Result[[]S2Grant] {
	return s2Call(b, true, func(session *s2Session) ([]S2Grant, error) {
		reply, err := session.client.ListGrants(session.ctx, resourceRef)
		if err != nil {
			return nil, err
		}
		if resourceRef == "" {
			session.pruneVisitors(reply.GetGrants())
			session.syncMesh(reply.GetGrants())
		}
		grants := make([]S2Grant, 0, len(reply.GetGrants()))
		for _, grant := range reply.GetGrants() {
			view, err := grantView(grant)
			if err != nil {
				return nil, err
			}
			grants = append(grants, view)
		}
		return grants, nil
	})
}

func (session *s2Session) sourceAccess(sourceID string) (*v1.ServiceAccess, error) {
	lookup := func(spaceID string) (*v1.ServiceAccess, error) {
		list, err := session.client.ListServices(session.ctx, spaceID)
		if err != nil {
			return nil, err
		}
		for _, listing := range list.Services {
			for _, source := range listing.Sources {
				if source.SourceId == sourceID && source.Access.Validate() == nil {
					return source.Access, nil
				}
			}
		}
		return nil, nil
	}
	if access, err := lookup(""); access != nil || err != nil {
		return access, err
	}
	// The default service listing excludes shares made through spaces.
	spaces, err := session.client.ListSpaces(session.ctx)
	if err != nil {
		return nil, err
	}
	for _, space := range spaces.Spaces {
		if access, err := lookup(space.SpaceId); access != nil || err != nil {
			return access, err
		}
	}
	return nil, s2Failure(v1.Reason_REASON_FORBIDDEN)
}

func (b *BootstrapBridge) RequestGrant(sourceID string) S2Result[S2Grant] {
	return s2Call(b, true, func(session *s2Session) (S2Grant, error) {
		access, err := session.sourceAccess(sourceID)
		if err != nil {
			return S2Grant{}, err
		}
		reply, err := session.client.RequestGrant(session.ctx, &v1.RequestGrantRequest{SourceId: sourceID, Access: access})
		if err != nil {
			return S2Grant{}, err
		}
		return grantView(reply.GetGrant())
	})
}

func (b *BootstrapBridge) ApproveGrant(grantID, hardExp string) S2Result[S2Grant] {
	return s2Call(b, true, func(session *s2Session) (S2Grant, error) {
		expiry, err := time.Parse(time.RFC3339, hardExp)
		if err != nil || expiry.Nanosecond() != 0 || !expiry.After(time.Now()) {
			return S2Grant{}, s2Failure(v1.Reason_REASON_INVALID_REQUEST)
		}
		list, err := session.client.ListGrants(session.ctx, "")
		if err != nil {
			return S2Grant{}, err
		}
		var access *v1.ServiceAccess
		for _, grant := range list.Grants {
			if grant.GrantId == grantID && grant.Access.Validate() == nil {
				access = grant.Access
			}
		}
		if access == nil {
			return S2Grant{}, s2Failure(v1.Reason_REASON_FORBIDDEN)
		}
		reply, err := session.client.ApproveGrant(session.ctx, grantID, &v1.GrantApproval{Access: access, HardExp: timestamppb.New(expiry)})
		if err != nil {
			return S2Grant{}, err
		}
		return grantView(reply.GetGrant())
	})
}

func (b *BootstrapBridge) RevokeGrant(grantID string) S2Result[any] {
	return s2Call(b, true, func(session *s2Session) (any, error) {
		if err := session.client.RevokeGrant(session.ctx, grantID); err != nil {
			return nil, err
		}
		session.closeVisitor(grantID)
		return nil, nil
	})
}

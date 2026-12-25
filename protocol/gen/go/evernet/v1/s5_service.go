package v1

import (
	"regexp"
	"slices"
)

var serviceLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (r *PublishServiceRequest) Validate() error {
	if r != nil && r.Alias != nil && !serviceLabel.MatchString(r.GetAlias()) {
		return ErrorReasonInvalidRequest("invalid service alias")
	}
	return r.GetAccess().Validate()
}

func (a *ServiceAccess) Validate() error {
	switch a.GetProtocol() {
	case "TCP", "UDP", "TCP+UDP":
	default:
		return ErrorReasonInvalidRequest("invalid service protocol")
	}
	if len(a.Ports) == 0 || len(a.Ports) > 16 {
		return ErrorReasonInvalidRequest("expected 1 to 16 ports")
	}
	seen := make(map[uint32]bool, len(a.Ports))
	for _, port := range a.Ports {
		if port == 0 || port > 65535 || seen[port] {
			return ErrorReasonInvalidRequest("invalid or repeated port")
		}
		seen[port] = true
	}
	return nil
}

// Allows checks one concrete transport and destination port.
func (a *ServiceAccess) Allows(protocol string, port uint32) bool {
	return (protocol == "TCP" || protocol == "UDP") && a.Validate() == nil &&
		(a.Protocol == protocol || a.Protocol == "TCP+UDP") && slices.Contains(a.Ports, port)
}

func (a *ServiceAccess) Includes(request *ServiceAccess) bool {
	if a.Validate() != nil || request.Validate() != nil || (a.Protocol != "TCP+UDP" && a.Protocol != request.Protocol) {
		return false
	}
	for _, port := range request.Ports {
		if !slices.Contains(a.Ports, port) {
			return false
		}
	}
	return true
}

package v1

import (
	khttp "github.com/go-kratos/kratos/v3/transport/http"
	"strings"
)

func bindLoginReset(ctx khttp.Context, in *ResetLoginPasswordRequest) error {
	if ctx.Request().URL.RawQuery != "" || ctx.Bind(in) != nil {
		return ErrorReasonInvalidRequest("invalid login reset request")
	}
	local, server, ok := strings.Cut(in.Mxid, ":")
	if !ok || len(local) < 2 || local[0] != '@' || server == "" || strings.ContainsAny(in.Mxid, " \t\n\r") ||
		strings.TrimSpace(in.RecoveryToken) == "" || strings.TrimSpace(in.NewPassword) == "" {
		return ErrorReasonInvalidRequest("invalid login reset request")
	}
	return nil
}

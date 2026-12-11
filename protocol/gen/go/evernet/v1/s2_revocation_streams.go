//revive:disable:var-naming The HTTP generator references these exact type names.

package v1

import (
	"context"
	"net/http"
	"time"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
)

type S2RevocationService_WatchRevocationsServer interface {
	Context() context.Context
	Send(*WatchRevocationsResponse) error
	SetWriteDeadline(time.Time) error
}

type S2RevocationService_WatchRevocationsClient interface {
	Recv() (*WatchRevocationsResponse, error)
	CloseSend() error
}

type s2SSECodecContext struct {
	khttp.Context
	request *http.Request
}

func (ctx s2SSECodecContext) Request() *http.Request { return ctx.request }

func newS2RevocationSSEStream(ctx khttp.Context) khttp.ServerStream {
	request := ctx.Request().Clone(ctx.Request().Context())
	request.Header.Set("Accept", "application/protojson")
	return khttp.NewServerSentEventServerStream(s2SSECodecContext{Context: ctx, request: request})
}

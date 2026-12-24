//revive:disable:var-naming The HTTP generator references these exact type names.

package v1

import (
	"context"
	"net/http"
	"time"

	khttp "github.com/go-kratos/kratos/v3/transport/http"
)

type UnifiedRevocationService_S5WatchRevocationsServer interface {
	Context() context.Context
	Send(*S5WatchRevocationsResponse) error
	SetWriteDeadline(time.Time) error
}

type UnifiedRevocationService_S5WatchRevocationsClient interface {
	Recv() (*S5WatchRevocationsResponse, error)
	CloseSend() error
}

type sseCodecContext struct {
	khttp.Context
	request *http.Request
}

func (ctx sseCodecContext) Request() *http.Request { return ctx.request }

func newRevocationSSEStream(ctx khttp.Context) khttp.ServerStream {
	request := ctx.Request().Clone(ctx.Request().Context())
	request.Header.Set("Accept", "application/protojson")
	return khttp.NewServerSentEventServerStream(sseCodecContext{Context: ctx, request: request})
}

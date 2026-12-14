// Package fake holds Payments' stand-ins for the world outside it: a Safaricom that answers as it is told, so the
// money path is tested without the real one. The real Daraja adapter arrives in M3.
package fake

import (
	"context"
	"fmt"
	"sync"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
)

// Gateway is a Safaricom that answers as it is told and remembers what it was asked. It is safe for concurrent
// use.
type Gateway struct {
	mu       sync.Mutex
	n        int
	Prompts  []ports.STKRequest // every prompt asked for, in order
	Queries  []string           // every CheckoutRequestID asked about
	initFn   func(ports.STKRequest) (ports.STKResponse, error)
	results  map[string]ports.STKQuery
	queryErr error
}

var _ ports.Gateway = (*Gateway)(nil)

// NewGateway returns a gateway that accepts every prompt with a fresh CheckoutRequestID and knows no result
// until one is set.
func NewGateway() *Gateway { return &Gateway{results: map[string]ports.STKQuery{}} }

// OnInitiate sets how the next prompts are answered. nil goes back to accepting.
func (g *Gateway) OnInitiate(fn func(ports.STKRequest) (ports.STKResponse, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.initFn = fn
}

// SetResult sets what Safaricom says about a CheckoutRequestID.
func (g *Gateway) SetResult(checkoutRequestID string, q ports.STKQuery) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.results[checkoutRequestID] = q
}

// FailQueries makes every query fail with err (nil restores them).
func (g *Gateway) FailQueries(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queryErr = err
}

// InitiateSTK records the request and answers it.
func (g *Gateway) InitiateSTK(ctx context.Context, _ ports.Credentials, r ports.STKRequest) (ports.STKResponse, error) {
	if err := ctx.Err(); err != nil {
		return ports.STKResponse{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Prompts = append(g.Prompts, r)
	if g.initFn != nil {
		return g.initFn(r)
	}
	g.n++
	return ports.STKResponse{
		CheckoutRequestID: fmt.Sprintf("ws_CO_%08d", g.n),
		MerchantRequestID: fmt.Sprintf("mr_%08d", g.n),
		Accepted:          true,
		Code:              "0",
		Description:       "Success. Request accepted for processing",
	}, nil
}

// QuerySTK records the question and answers it.
func (g *Gateway) QuerySTK(ctx context.Context, _ ports.Credentials, checkoutRequestID string) (ports.STKQuery, error) {
	if err := ctx.Err(); err != nil {
		return ports.STKQuery{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.Queries = append(g.Queries, checkoutRequestID)
	if g.queryErr != nil {
		return ports.STKQuery{}, g.queryErr
	}
	return g.results[checkoutRequestID], nil
}

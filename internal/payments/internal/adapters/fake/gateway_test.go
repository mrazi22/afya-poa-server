package fake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/payments/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/payments/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/money"
)

func request(t *testing.T) ports.STKRequest {
	t.Helper()
	amt, err := money.Shillings(500)
	if err != nil {
		t.Fatal(err)
	}
	return ports.STKRequest{Amount: amt, Phone: "+254712345678", Reference: "AP234567", Description: "Consultation", CallbackURL: "https://example.test/cb"}
}

func TestTheFakeGatewayAcceptsPromptsWithFreshIdsAndRemembersThem(t *testing.T) {
	g := fake.NewGateway()
	var _ ports.Gateway = g
	first, err := g.InitiateSTK(context.Background(), ports.Credentials{}, request(t))
	if err != nil || !first.Accepted || first.CheckoutRequestID == "" {
		t.Fatalf("%+v, %v", first, err)
	}
	second, _ := g.InitiateSTK(context.Background(), ports.Credentials{}, request(t))
	if second.CheckoutRequestID == first.CheckoutRequestID || second.MerchantRequestID == first.MerchantRequestID {
		t.Errorf("two prompts share an id: %+v %+v", first, second)
	}
	if len(g.Prompts) != 2 || g.Prompts[0].Reference != "AP234567" {
		t.Errorf("prompts %+v", g.Prompts)
	}
}

func TestTheFakeGatewayAnswersAsItIsToldIncludingTimeoutsAndMalformedAnswers(t *testing.T) {
	g := fake.NewGateway()
	ctx := context.Background()
	for _, want := range []error{ports.ErrGatewayTimeout, ports.ErrGatewayUnavailable, ports.ErrGatewayMalformed} {
		g.OnInitiate(func(ports.STKRequest) (ports.STKResponse, error) { return ports.STKResponse{}, want })
		if _, err := g.InitiateSTK(ctx, ports.Credentials{}, request(t)); !errors.Is(err, want) {
			t.Errorf("err = %v, want %v", err, want)
		}
	}
	g.OnInitiate(func(ports.STKRequest) (ports.STKResponse, error) {
		return ports.STKResponse{Accepted: false, Code: "1", Description: "Invalid phone"}, nil
	})
	if r, err := g.InitiateSTK(ctx, ports.Credentials{}, request(t)); err != nil || r.Accepted || r.Code != "1" {
		t.Errorf("a refusal: %+v, %v", r, err)
	}
	g.OnInitiate(nil)
	if r, _ := g.InitiateSTK(ctx, ports.Credentials{}, request(t)); !r.Accepted {
		t.Error("back to accepting did not work")
	}
}

func TestTheFakeGatewayKnowsOnlyTheResultsItWasGiven(t *testing.T) {
	g := fake.NewGateway()
	ctx := context.Background()
	if q, err := g.QuerySTK(ctx, ports.Credentials{}, "ws_CO_1"); err != nil || q.Known {
		t.Errorf("an unknown prompt: %+v, %v", q, err)
	}
	g.SetResult("ws_CO_1", ports.STKQuery{Known: true, ResultCode: 0, Description: "paid"})
	if q, _ := g.QuerySTK(ctx, ports.Credentials{}, "ws_CO_1"); !q.Known || q.ResultCode != 0 {
		t.Errorf("a result that was set: %+v", q)
	}
	g.FailQueries(ports.ErrGatewayTimeout)
	if _, err := g.QuerySTK(ctx, ports.Credentials{}, "ws_CO_1"); !errors.Is(err, ports.ErrGatewayTimeout) {
		t.Errorf("a failing query: %v", err)
	}
	g.FailQueries(nil)
	if _, err := g.QuerySTK(ctx, ports.Credentials{}, "ws_CO_1"); err != nil {
		t.Errorf("a restored query: %v", err)
	}
	if len(g.Queries) != 4 {
		t.Errorf("queries %v", g.Queries)
	}
}

func TestTheFakeGatewayGivesUpWhenTheCallerHas(t *testing.T) {
	g := fake.NewGateway()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.InitiateSTK(ctx, ports.Credentials{}, request(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("initiate: %v", err)
	}
	if _, err := g.QuerySTK(ctx, ports.Credentials{}, "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("query: %v", err)
	}
	if len(g.Prompts) != 0 || len(g.Queries) != 0 {
		t.Error("a cancelled call was recorded")
	}
}

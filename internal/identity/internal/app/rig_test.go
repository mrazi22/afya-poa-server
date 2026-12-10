package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/adapters/fake"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// rig is patient sign-in built from the fakes, with a clock that only moves when a test says so.
type rig struct {
	t        *testing.T
	svc      *app.Service
	clock    *clock.Fake
	store    *fake.Store
	rates    *fake.RateStore
	msg      *fake.Messenger
	seal     *fake.Sealer
	clinics  *fake.Clinics
	bookings *fake.Bookings
	audit    *fake.Audit
	events   *fake.Events
	logs     *bytes.Buffer
	clinic   ids.ID
	solved   int // proofs of work the "browser" solved
}

// start is 09:00 in Nairobi, nowhere near a change of budget day.
var start = time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)

const (
	phoneA = "0712 345 678"
	phoneB = "0722 111 222"
)

func newRig(t *testing.T, budget domain.CodeBudget) *rig {
	t.Helper()
	r := &rig{
		t: t, clock: clock.NewFake(start), store: fake.NewStore(), rates: fake.NewRateStore(),
		msg: &fake.Messenger{}, seal: &fake.Sealer{}, clinics: &fake.Clinics{}, bookings: &fake.Bookings{},
		audit: &fake.Audit{}, events: &fake.Events{}, logs: &bytes.Buffer{}, clinic: ids.New(),
	}
	r.clinics.Open(r.clinic, budget)
	svc, err := app.New(app.Service{
		Store: r.store, Rates: r.rates, Secrets: app.Secrets{Hasher: hasher(t)}, Clock: r.clock,
		Messenger: r.msg, Sealer: r.seal, Clinics: r.clinics, Bookings: r.bookings, Audit: r.audit, Events: r.events,
		Log:    slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Tuning: app.Tuning{ProofBits: 8}, // a quick puzzle: the test plays the browser
	})
	if err != nil {
		t.Fatal(err)
	}
	r.svc = svc
	return r
}

// ctx is a request from the given address.
func (r *rig) ctx(ip string) context.Context {
	return principal.WithRequest(context.Background(), principal.Request{ID: ids.New(), IP: ip, UserAgent: "Mozilla/5.0 (test)"})
}

func (r *rig) advance(d time.Duration) { r.clock.Advance(d) }

// solve is what the patient's browser does with a challenge.
func solve(c app.Challenge) string {
	for i := 0; ; i++ {
		s := strconv.Itoa(i)
		if domain.SolvesWork(c.Token, s, c.Bits) {
			return s
		}
	}
}

// ask asks for a code the way the page does: when the answer is "solve this first", it solves it
// and asks again.
func (r *rig) ask(phone, ip string) (app.CodeSent, error) {
	r.t.Helper()
	return r.askAt(r.clinic, phone, ip)
}

func (r *rig) askAt(clinic ids.ID, phone, ip string) (app.CodeSent, error) {
	r.t.Helper()
	in := app.CodeRequest{Clinic: clinic, Phone: phone}
	for range 3 {
		sent, err := r.svc.RequestCode(r.ctx(ip), in)
		var need *app.ChallengeRequiredError
		if errors.As(err, &need) {
			r.solved++
			in.Proof = &app.Proof{Token: need.Challenge.Token, Solution: solve(need.Challenge)}
			continue
		}
		return sent, err
	}
	r.t.Fatal("a proof of work was asked for three times running")
	return app.CodeSent{}, nil
}

// lastCode is the code the patient would have been texted.
func (r *rig) lastCode() string {
	r.t.Helper()
	m, ok := r.msg.Last()
	if !ok {
		r.t.Fatal("no code was sent")
	}
	return m.Code
}

func (r *rig) verify(phone, code, ip string) (app.SignedIn, error) {
	return r.svc.VerifyCode(r.ctx(ip), app.CodeCheck{Clinic: r.clinic, Phone: phone, Code: code})
}

// signIn asks for a code and types it.
func (r *rig) signIn(phone, ip string) app.SignedIn {
	r.t.Helper()
	if _, err := r.ask(phone, ip); err != nil {
		r.t.Fatalf("ask for a code: %v", err)
	}
	s, err := r.verify(phone, r.lastCode(), ip)
	if err != nil {
		r.t.Fatalf("verify the code: %v", err)
	}
	return s
}

func (r *rig) authenticate(token string, a app.Activity) (context.Context, app.SessionView, error) {
	return r.svc.Authenticate(r.ctx("10.9.9.9"), r.clinic, token, a)
}

// phoneN is a valid Kenyan mobile number, different for each n.
func phoneN(n int) string { return fmt.Sprintf("07%08d", n) }

// ipN is an address, different for each n.
func ipN(n int) string { return fmt.Sprintf("10.%d.%d.%d", n/65536%256, n/256%256, n%256) }

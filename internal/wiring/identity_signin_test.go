package wiring_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mrazi22/afya-poa-server/internal/audit"
	"github.com/mrazi22/afya-poa-server/internal/identity"
	"github.com/mrazi22/afya-poa-server/internal/platform/clock"
	"github.com/mrazi22/afya-poa-server/internal/platform/crypto"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
	"github.com/mrazi22/afya-poa-server/internal/wiring"
)

// These tests are patient sign-in whole: the real module on the real migrated database, as the API's
// role, with the real audit module writing the trail, and stand-ins only for the modules that do not
// exist yet (Messaging, the clinic keys, Tenancy's clinic policy, the bookings). The use cases' own
// rules are tested in internal/identity; here the question is whether the parts fit: that what the
// use cases record is something the audit catalogue accepts and the database stores, that the
// grants are enough and no more, and that nothing secret is written anywhere.

// captureMessenger is a Messaging that keeps the codes it was asked to send.
type captureMessenger struct {
	mu   sync.Mutex
	sent []identity.CodeMessage
}

func (m *captureMessenger) SendCode(_ context.Context, c identity.CodeMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, c)
	return nil
}
func (m *captureMessenger) LinkUsed(context.Context, ids.ID, ids.ID) error { return nil }
func (m *captureMessenger) last() identity.CodeMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent[len(m.sent)-1]
}
func (m *captureMessenger) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

// aesSealer seals with one AES-GCM key and binds each value to its clinic.
type aesSealer struct{ aead cipher.AEAD }

func newSealer(t *testing.T) aesSealer {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	return aesSealer{aead}
}

func (s aesSealer) Seal(_ context.Context, clinic ids.ID, plain []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, plain, []byte(clinic.String())), nil
}

func (s aesSealer) Open(_ context.Context, clinic ids.ID, sealed []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n {
		return nil, errors.New("not sealed")
	}
	return s.aead.Open(nil, sealed[:n], sealed[n:], []byte(clinic.String()))
}

type openClinics struct{ budget identity.CodeBudget }

func (c openClinics) SignInPolicy(context.Context, ids.ID) (identity.ClinicPolicy, error) {
	return identity.ClinicPolicy{SignInOpen: true, Budget: c.budget}, nil
}

type nobodyBooked struct{}

func (nobodyBooked) HasBooking(context.Context, ids.ID, identity.Phone) (bool, error) {
	return false, nil
}

// A year no other test uses, so the rate events these tests make can be told apart and removed.
var (
	signInStart  = time.Date(2031, 3, 1, 6, 0, 0, 0, time.UTC)
	signInYear   = [2]time.Time{time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)}
	signInPhone  = "0733 987 654"
	signInPhones = []string{"0733 987 654", "0733987654", "733987654", "254733987654", "+254733987654"}
)

type signInEnv struct {
	t      *testing.T
	owner  *pgxpool.Pool
	app    *pgxpool.Pool
	mod    *identity.Module
	msg    *captureMessenger
	clock  *clock.Fake
	clinic ids.ID
}

func newSignIn(t *testing.T, budget identity.CodeBudget, tuning identity.Tuning) *signInEnv {
	t.Helper()
	owner, _ := migratedPool(t)
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 25
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE app_role`)
		return err
	}
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	hasher, err := crypto.NewKeyedHasher(bytes.Repeat([]byte{5}, crypto.MinKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	trail, err := wiring.Audit(audit.Deps{Pool: app, Hasher: hasher})
	if err != nil {
		t.Fatal(err)
	}
	// A browser would be given a puzzle after a few requests; these tests do not solve them.
	tuning.RiskPhoneCodes, tuning.RiskIPCodes, tuning.RiskBudgetPercent = 1000, 1000, 1000
	e := &signInEnv{t: t, owner: owner, app: app, msg: &captureMessenger{}, clock: clock.NewFake(signInStart), clinic: ids.New()}
	e.mod, err = wiring.Identity(wiring.IdentityDeps{
		Audit: trail.Audit(), Clock: e.clock, Pool: app, Hasher: hasher, Tuning: tuning,
		Messenger: e.msg, Sealer: newSealer(t), Clinics: openClinics{budget: budget}, Bookings: nobodyBooked{},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.cleanRates()
	t.Cleanup(e.cleanUp)
	return e
}

func (e *signInEnv) cleanRates() {
	_, _ = e.owner.Exec(context.Background(), `DELETE FROM identity.rate_event WHERE at >= $1 AND at < $2`, signInYear[0], signInYear[1])
}

// cleanUp removes what the test made. The trail is append-only, so removing its entries turns the
// triggers off for the cleanup's own session, which only a superuser may do.
func (e *signInEnv) cleanUp() {
	ctx := context.Background()
	e.cleanRates()
	for _, table := range []string{"identity.patient_session", "identity.otp_challenge", "identity.outbox"} {
		_, _ = e.owner.Exec(ctx, `DELETE FROM `+table+` WHERE clinic_id = $1`, e.clinic)
	}
	tx, err := e.owner.Begin(ctx)
	if err != nil {
		e.t.Errorf("clean up: %v", err)
		return
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
		e.t.Errorf("clean up: %v", err)
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM audit.entry WHERE clinic_id = $1`, e.clinic); err != nil {
		e.t.Errorf("clean up: %v", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		e.t.Errorf("clean up: %v", err)
	}
}

// request is a request from an address, with the browser the tests pretend to use.
func (e *signInEnv) request(ip string) context.Context {
	return principal.WithRequest(context.Background(), principal.Request{ID: ids.New(), IP: ip, UserAgent: "Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36"})
}

func (e *signInEnv) ask(phone, ip string) (identity.CodeSent, error) {
	return e.mod.Patients().RequestCode(e.request(ip), identity.CodeRequest{Clinic: e.clinic, Phone: phone})
}

func (e *signInEnv) verify(phone, code, ip string) (identity.SignedIn, error) {
	return e.mod.Patients().VerifyCode(e.request(ip), identity.CodeCheck{Clinic: e.clinic, Phone: phone, Code: code})
}

func (e *signInEnv) signIn(phone, ip string) identity.SignedIn {
	e.t.Helper()
	if _, err := e.ask(phone, ip); err != nil {
		e.t.Fatalf("ask: %v", err)
	}
	in, err := e.verify(phone, e.msg.last().Code, ip)
	if err != nil {
		e.t.Fatalf("verify: %v", err)
	}
	return in
}

type trailEntry struct {
	Action, Outcome, Category, ActorKind string
	ActorID, SubjectKind, SubjectID      *string
	Reason, SessionID                    *string
}

func (e *signInEnv) trail() []trailEntry {
	e.t.Helper()
	rows, err := e.owner.Query(context.Background(), `
		SELECT action, outcome, category, actor_kind, actor_id::text, subject_kind, subject_id::text, reason, session_id::text
		  FROM audit.entry WHERE clinic_id = $1 ORDER BY id`, e.clinic)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[trailEntry])
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *signInEnv) actions() []string {
	var out []string
	for _, x := range e.trail() {
		out = append(out, x.Action)
	}
	return out
}

type outboxEvent struct{ Type, Payload string }

func (e *signInEnv) events() []outboxEvent {
	e.t.Helper()
	rows, err := e.owner.Query(context.Background(), `SELECT type, payload::text FROM identity.outbox WHERE clinic_id = $1 ORDER BY occurred_at, id`, e.clinic)
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[outboxEvent])
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *signInEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.owner.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// dump is everything the sign-in left in the database, as text: the clinic's codes, sessions,
// events and trail entries, and every rate event of the test's year.
func (e *signInEnv) dump() string {
	e.t.Helper()
	var b strings.Builder
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`SELECT to_jsonb(t)::text FROM identity.otp_challenge t WHERE clinic_id = $1`, []any{e.clinic}},
		{`SELECT to_jsonb(t)::text FROM identity.patient_session t WHERE clinic_id = $1`, []any{e.clinic}},
		{`SELECT to_jsonb(t)::text FROM identity.outbox t WHERE clinic_id = $1`, []any{e.clinic}},
		{`SELECT to_jsonb(t)::text FROM audit.entry t WHERE clinic_id = $1`, []any{e.clinic}},
		{`SELECT to_jsonb(t)::text FROM identity.rate_event t WHERE at >= $1 AND at < $2`, []any{signInYear[0], signInYear[1]}},
	} {
		rows, err := e.owner.Query(context.Background(), q.sql, q.args...)
		if err != nil {
			e.t.Fatal(err)
		}
		texts, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			e.t.Fatal(err)
		}
		for _, s := range texts {
			b.WriteString(s)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func TestPatientSignInEndToEnd(t *testing.T) {
	e := newSignIn(t, identity.CodeBudget{}, identity.Tuning{})
	p := e.mod.Patients()

	sent, err := e.mod.Patients().RequestCode(e.request("10.1.2.3"), identity.CodeRequest{Clinic: e.clinic, Phone: signInPhone, ReturnTo: "/shifa/health-history?step=2"})
	if err != nil {
		t.Fatal(err)
	}
	if sent.ResendAfter != 30*time.Second || !sent.ExpiresAt.Equal(signInStart.Add(10*time.Minute)) {
		t.Errorf("%+v", sent)
	}
	msg := e.msg.last()
	if msg.Phone != "+254733987654" || msg.Clinic != e.clinic || len(msg.Code) != 6 {
		t.Fatalf("message %+v", msg)
	}

	// The challenge row holds hashes and the return address, and nothing a person could read.
	if n := e.count(`SELECT count(*) FROM identity.otp_challenge WHERE clinic_id = $1 AND return_to = '/shifa/health-history?step=2' AND phone_enc IS NULL AND octet_length(code_hash) = 32`, e.clinic); n != 1 {
		t.Errorf("%d matching challenge rows", n)
	}

	in, err := e.verify(signInPhone, msg.Code, "10.1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	if in.ReturnTo != "/shifa/health-history?step=2" || !in.ExpiresAt.Equal(signInStart.Add(2*time.Hour)) || len(in.Token) < 40 {
		t.Errorf("signed in as %+v", in)
	}

	// The session is the actor of the next request, until it is bound.
	ctx, view, err := p.Authenticate(e.request("10.1.2.3"), e.clinic, in.Token, identity.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	actor, ok := identity.ActorFrom(ctx)
	var sessionID string
	if err := e.owner.QueryRow(context.Background(), `SELECT id::text FROM identity.patient_session WHERE clinic_id = $1`, e.clinic).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if !ok || actor.Kind != principal.Patient || actor.Bound || actor.Clinic != e.clinic || actor.ID.String() != sessionID || actor.SessionID.String() != sessionID {
		t.Errorf("actor %+v, session %s", actor, sessionID)
	}
	if string(view.State) != "PHONE_VERIFIED" {
		t.Errorf("state %s", view.State)
	}
	if phone, err := p.VerifiedPhone(ctx); err != nil || phone != "+254733987654" {
		t.Errorf("verified phone %q, %v", phone, err)
	}

	// The trail: a code asked for by a challenge, a login by the session it made. Both SECURITY,
	// both ALLOWED, neither holding a number.
	trail := e.trail()
	if got := e.actions(); strings.Join(got, ",") != "identity.otp.requested,identity.login.succeeded" {
		t.Fatalf("trail %v", got)
	}
	req, login := trail[0], trail[1]
	if req.ActorKind != "PATIENT" || req.SubjectKind == nil || *req.SubjectKind != "challenge" || req.ActorID == nil || *req.ActorID != *req.SubjectID || req.Category != "SECURITY" || req.Outcome != "ALLOWED" {
		t.Errorf("otp.requested: %+v", req)
	}
	if login.ActorKind != "PATIENT" || login.SubjectKind == nil || *login.SubjectKind != "session" || *login.SubjectID != sessionID || *login.ActorID != sessionID {
		t.Errorf("login.succeeded: %+v", login)
	}

	// Signing out ends it at once, and the cookie is dead.
	if err := p.SignOut(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Authenticate(e.request("10.1.2.3"), e.clinic, in.Token, identity.UserAction); !errors.Is(err, identity.ErrNoSession) {
		t.Errorf("after signing out: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM identity.patient_session WHERE clinic_id = $1 AND state = 'ENDED' AND end_reason = 'SIGN_OUT'`, e.clinic); n != 1 {
		t.Errorf("%d ended sessions", n)
	}

	// T14: nothing secret is anywhere in the database: not the code, the cookie, the phone number in
	// any form, the address or the browser.
	dump := e.dump()
	for name, secret := range map[string]string{"the cookie": in.Token, "the address": "10.1.2.3", "the browser": "Mozilla"} {
		if strings.Contains(dump, secret) || strings.Contains(dump, hex.EncodeToString([]byte(secret))) {
			t.Errorf("%s is in the database", name)
		}
	}
	for _, form := range signInPhones {
		if strings.Contains(dump, form) || strings.Contains(dump, hex.EncodeToString([]byte(form))) {
			t.Errorf("the phone number as %q is in the database", form)
		}
	}
	// A code is six digits, so it is looked for as a value on its own: inside a hash's hex it would
	// be a coincidence.
	if strings.Contains(dump, `"`+msg.Code+`"`) || strings.Contains(dump, hex.EncodeToString([]byte(msg.Code))) {
		t.Error("the code is in the database")
	}
}

func TestAWrongCodeIsOnTheTrailAndTheRightOneStillWorks(t *testing.T) {
	e := newSignIn(t, identity.CodeBudget{}, identity.Tuning{})
	if _, err := e.ask(signInPhone, "10.1.2.3"); err != nil {
		t.Fatal(err)
	}
	code := e.msg.last().Code
	wrong := "000000"
	if code == wrong {
		wrong = "000001"
	}
	if _, err := e.verify(signInPhone, wrong, "10.1.2.3"); err != identity.ErrInvalidCode {
		t.Fatalf("got %v", err)
	}
	// A code for a phone that never asked looks the same to the patient, and is on the trail with no subject.
	if _, err := e.verify("0700 000 001", "123456", "10.1.2.3"); err != identity.ErrInvalidCode {
		t.Fatalf("got %v", err)
	}
	if _, err := e.verify(signInPhone, code, "10.1.2.3"); err != nil {
		t.Fatalf("the right code after a wrong one: %v", err)
	}
	trail := e.trail()
	if got := strings.Join(e.actions(), ","); got != "identity.otp.requested,identity.login.failed,identity.login.failed,identity.login.succeeded" {
		t.Fatalf("trail %s", got)
	}
	if trail[1].SubjectKind == nil || *trail[1].SubjectKind != "challenge" || trail[2].SubjectKind != nil {
		t.Errorf("subjects: %+v, %+v", trail[1], trail[2])
	}
	if n := e.count(`SELECT attempts FROM identity.otp_challenge WHERE clinic_id = $1`, e.clinic); n != 2 {
		t.Errorf("%d tries recorded, want 2 (one wrong, one right)", n)
	}
}

func TestOnlyOneOfManyConcurrentRightCodesGetsInOnTheRealDatabase(t *testing.T) {
	e := newSignIn(t, identity.CodeBudget{}, identity.Tuning{})
	if _, err := e.ask(signInPhone, "10.1.2.3"); err != nil {
		t.Fatal(err)
	}
	code := e.msg.last().Code
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, other := 0, []error{}
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.verify(signInPhone, code, "10.1.2.3")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else {
				other = append(other, err)
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Errorf("%d logins from one code; other errors: %v", won, other)
	}
	for _, err := range other {
		if err != identity.ErrInvalidCode {
			t.Errorf("a loser got %v", err)
		}
	}
	if n := e.count(`SELECT count(*) FROM identity.patient_session WHERE clinic_id = $1`, e.clinic); n != 1 {
		t.Errorf("%d sessions", n)
	}
}

func TestBindingAndRevokingSessionsAreOnTheTrailWithAReasonFromTheList(t *testing.T) {
	e := newSignIn(t, identity.CodeBudget{}, identity.Tuning{})
	p := e.mod.Patients()
	in := e.signIn(signInPhone, "10.1.2.3")
	ctx, _, err := p.Authenticate(e.request("10.1.2.3"), e.clinic, in.Token, identity.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	patient := ids.New()
	if err := p.BindPatient(ctx, patient); err != nil {
		t.Fatal(err)
	}
	bound, _, err := p.Authenticate(e.request("10.1.2.3"), e.clinic, in.Token, identity.UserAction)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := identity.ActorFrom(bound); !a.Bound || a.ID != patient {
		t.Errorf("actor %+v", a)
	}

	admin := ids.New()
	staff := principal.With(e.request("10.9.9.9"), principal.Principal{Kind: principal.Staff, ID: admin, Role: "admin", Clinic: e.clinic, SessionID: ids.New()})
	if err := p.EndSessionsFor(staff, patient, "PHONE_CHANGED"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Authenticate(e.request("10.1.2.3"), e.clinic, in.Token, identity.UserAction); !errors.Is(err, identity.ErrNoSession) {
		t.Errorf("after the revoke: %v", err)
	}
	last := e.trail()[len(e.trail())-1]
	if last.Action != "identity.session.revoked" || last.ActorKind != "STAFF" || *last.ActorID != admin.String() ||
		*last.Reason != "PHONE_CHANGED" || *last.SubjectKind != "patient" || *last.SubjectID != patient.String() {
		t.Errorf("recorded %+v", last)
	}

	// Every reason another module may give is one the catalogue accepts, and no other is.
	for _, why := range identity.SessionEndReasons() {
		if err := p.EndSessionsFor(staff, patient, why); err != nil {
			t.Errorf("%s: %v", why, err)
		}
	}
	for _, why := range []string{"SIGN_OUT", "IDLE", "", "because"} {
		if err := p.EndSessionsFor(staff, patient, why); !errors.Is(err, identity.ErrBadReason) {
			t.Errorf("%q: %v", why, err)
		}
	}
}

func TestALimitRunningOutIsOneTrailEntryAndOneAlertHoweverManyAreTurnedAway(t *testing.T) {
	e := newSignIn(t, identity.CodeBudget{}, identity.Tuning{IPLimits: []identity.Limit{{Window: time.Hour, Max: 2}}})
	for i := range 2 {
		if _, err := e.ask(fmt.Sprintf("070000000%d", i), "10.1.2.3"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 2; i < 12; i++ { // ten more, each from the same address, each turned away
		_, err := e.ask(fmt.Sprintf("07000000%02d", i), "10.1.2.3")
		var wait *identity.TooManyTriesError
		if !errors.Is(err, identity.ErrTooManyTries) || !errors.As(err, &wait) || wait.RetryAfter <= 0 {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if e.msg.count() != 2 {
		t.Errorf("%d codes sent", e.msg.count())
	}
	var trips int
	for _, x := range e.trail() {
		if x.Action == "identity.rate_limit.tripped" {
			trips++
			if x.Reason == nil || *x.Reason != "otp_ip" || x.SubjectKind != nil {
				t.Errorf("trip entry %+v", x)
			}
		}
	}
	if trips != 1 {
		t.Errorf("%d trip entries, want 1", trips)
	}
	anomalies := 0
	for _, ev := range e.events() {
		if ev.Type == "auth.anomaly" {
			anomalies++
			if !strings.Contains(ev.Payload, `"otp_ip"`) {
				t.Errorf("payload %s", ev.Payload)
			}
		}
	}
	if anomalies != 1 {
		t.Errorf("%d anomaly events, want 1", anomalies)
	}
}

func TestTheClinicsDayOfCodesRaisesItsAlertsOnTheRealOutbox(t *testing.T) {
	e := newSignIn(t, identity.CodeBudget{Daily: 10, ReservedPercent: 20}, identity.Tuning{})
	for i := range 8 {
		if _, err := e.ask(fmt.Sprintf("07110000%02d", i), fmt.Sprintf("10.2.0.%d", i)); err != nil {
			t.Fatalf("code %d: %v", i+1, err)
		}
	}
	if _, err := e.ask("0711000099", "10.2.0.99"); !errors.Is(err, identity.ErrBudgetUsedUp) {
		t.Fatalf("the ninth: %v", err)
	}
	var thresholds []string
	for _, ev := range e.events() {
		if ev.Type == identity.EventCodeBudgetThreshold {
			thresholds = append(thresholds, ev.Payload)
		}
	}
	if len(thresholds) != 2 || !strings.Contains(thresholds[0], `"percent": 80`) || !strings.Contains(thresholds[1], `"percent": 100`) ||
		!strings.Contains(thresholds[1], `"day": "2031-03-01"`) || !strings.Contains(thresholds[1], `"limit": 8`) {
		t.Errorf("thresholds %v", thresholds)
	}
}

func TestSignInThatCannotBeBuiltOrIsLeftOffFailsClosed(t *testing.T) {
	trail := audit.NewFake()

	// Without the pool or the hasher the module is built, and refuses everything.
	off, err := wiring.Identity(wiring.IdentityDeps{Audit: trail})
	if err != nil {
		t.Fatal(err)
	}
	ctx := principal.WithRequest(context.Background(), principal.Request{ID: ids.New(), IP: "10.1.2.3"})
	if _, err := off.Patients().RequestCode(ctx, identity.CodeRequest{Clinic: ids.New(), Phone: signInPhone}); !errors.Is(err, identity.ErrPatientSignInOff) {
		t.Errorf("RequestCode: %v", err)
	}
	if _, err := off.Patients().VerifyCode(ctx, identity.CodeCheck{Clinic: ids.New(), Phone: signInPhone, Code: "123456"}); !errors.Is(err, identity.ErrPatientSignInOff) {
		t.Errorf("VerifyCode: %v", err)
	}
	if _, _, err := off.Patients().Authenticate(ctx, ids.New(), "any-cookie", identity.UserAction); !errors.Is(err, identity.ErrNoSession) {
		t.Errorf("Authenticate accepted a cookie: %v", err)
	}

	// A half-configured module is a mistake, not a feature.
	hasher, _ := crypto.NewKeyedHasher(bytes.Repeat([]byte{5}, crypto.MinKeyBytes))
	if _, err := wiring.Identity(wiring.IdentityDeps{Audit: trail, Hasher: hasher}); err == nil {
		t.Error("built with a hasher and no pool")
	}
	if _, err := wiring.Identity(wiring.IdentityDeps{}); err == nil {
		t.Error("built with no audit")
	}
}

func TestUntilTheOtherModulesExistNothingIsSentSealedOrOpened(t *testing.T) {
	owner, _ := migratedPool(t)
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, err := c.Exec(ctx, `SET ROLE app_role`); return err }
	app, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	hasher, _ := crypto.NewKeyedHasher(bytes.Repeat([]byte{5}, crypto.MinKeyBytes))
	trail, _ := wiring.Audit(audit.Deps{Pool: app, Hasher: hasher})
	mod, err := wiring.Identity(wiring.IdentityDeps{Audit: trail.Audit(), Pool: app, Hasher: hasher}) // no neighbours at all
	if err != nil {
		t.Fatal(err)
	}
	clinic := ids.New()
	t.Cleanup(func() {
		for _, table := range []string{"identity.patient_session", "identity.otp_challenge", "identity.outbox"} {
			_, _ = owner.Exec(context.Background(), `DELETE FROM `+table+` WHERE clinic_id = $1`, clinic)
		}
	})
	ctx := principal.WithRequest(context.Background(), principal.Request{ID: ids.New(), IP: "10.7.7.7"})
	if _, err := mod.Patients().RequestCode(ctx, identity.CodeRequest{Clinic: clinic, Phone: signInPhone}); !errors.Is(err, identity.ErrClinicUnavailable) {
		t.Errorf("a clinic nobody has opened took a code: %v", err)
	}
	if _, err := mod.Patients().VerifyCode(ctx, identity.CodeCheck{Clinic: clinic, Phone: signInPhone, Code: "123456"}); !errors.Is(err, identity.ErrClinicUnavailable) {
		t.Errorf("a clinic nobody has opened took a login: %v", err)
	}
	var n int
	if err := owner.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM identity.otp_challenge WHERE clinic_id = $1) + (SELECT count(*) FROM identity.patient_session WHERE clinic_id = $1)`, clinic).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows were written for a closed clinic (%v)", n, err)
	}
}

// Every fact patient sign-in records is an action the catalogue has, in the shape the use cases
// record it, and the catalogue refuses the shapes they must never use.
func TestEveryFactOfSignInIsAnAuditActionTheCatalogueAccepts(t *testing.T) {
	if len(wiring.FactActions) != len(identity.Facts()) {
		t.Errorf("%d facts, %d actions", len(identity.Facts()), len(wiring.FactActions))
	}
	for _, f := range identity.Facts() {
		if _, ok := wiring.FactActions[f]; !ok {
			t.Errorf("fact %q has no audit action", f)
		}
	}

	trail := audit.NewFake()
	clinic := ids.New()
	ctx := principal.With(context.Background(), principal.Principal{Kind: principal.Patient, ID: ids.New(), Clinic: clinic})
	subject := func(kind string) audit.Subject { return audit.Subject{Kind: kind, ID: ids.New()} }
	good := []audit.Entry{
		{Action: audit.IdentityOTPRequested, Subject: subject("challenge")},
		{Action: audit.IdentityLoginSucceeded, Subject: subject("session")},
		{Action: audit.IdentityLoginFailed, Subject: subject("challenge")},
		{Action: audit.IdentityLoginFailed}, // a phone that never asked
	}
	for _, why := range identity.SessionEndReasons() {
		good = append(good, audit.Entry{Action: audit.IdentitySessionRevoked, Subject: subject("patient"), Reason: why})
	}
	for _, scope := range []string{"otp_phone", "otp_ip", "otp_clinic", "dob_phone", "login_ip"} {
		good = append(good, audit.Entry{Action: audit.IdentityRateLimitTripped, Reason: scope})
	}
	for _, e := range good {
		if err := trail.Record(ctx, nil, e); err != nil {
			t.Errorf("%s %q: %v", e.Action, e.Reason, err)
		}
	}
	bad := map[string]audit.Entry{
		"a reason on a code request":     {Action: audit.IdentityOTPRequested, Subject: subject("challenge"), Reason: "wrong"},
		"a code request with no subject": {Action: audit.IdentityOTPRequested},
		"a revoke with no reason":        {Action: audit.IdentitySessionRevoked, Subject: subject("patient")},
		"a revoke of a session":          {Action: audit.IdentitySessionRevoked, Subject: subject("session"), Reason: "MERGED"},
		"a trip with a phone as reason":  {Action: audit.IdentityRateLimitTripped, Reason: "+254733987654"},
		"a trip with no reason":          {Action: audit.IdentityRateLimitTripped},
		"a login by a clinic":            {Action: audit.IdentityLoginSucceeded, Subject: subject("clinic")},
	}
	for name, e := range bad {
		if err := trail.Record(ctx, nil, e); err == nil {
			t.Errorf("the catalogue accepted %s", name)
		}
	}
}

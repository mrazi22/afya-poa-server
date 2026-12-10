package app

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/identity/internal/authz"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/identity/internal/ports"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/platform/principal"
)

// Activity says whether a request is the patient doing something. Only that extends the 15 idle
// minutes (UX-X-3): a page that checks the payment status in the background must not keep a
// session alive on a phone nobody is holding.
type Activity int

// The two kinds of request.
const (
	Background Activity = iota
	UserAction
)

// SessionView is what the patient's own page may be told about its session: its state and when it
// ends, and nothing else.
type SessionView struct {
	State         domain.SessionState
	IdleExpiresAt time.Time
	ExpiresAt     time.Time
}

// maxToken is longer than any cookie value we make (43 characters); anything longer is not ours.
const maxToken = 128

// Authenticate turns a cookie value into the actor of this request (design section 6.2). It
// looks the session up in the database every time, so an ended session stops working at once (the
// design allows a minute; not caching is stricter and costs one indexed read). The session must
// belong to the clinic whose page this is: a cookie from another clinic is simply not found.
// Every way a session can fail to be usable is the same error, ErrNoSession.
//
// A session found past its idle or absolute limit is ended on the spot, with the reason.
func (s *Service) Authenticate(ctx context.Context, clinic ids.ID, token string, activity Activity) (context.Context, SessionView, error) {
	if clinic.IsZero() || token == "" || len(token) > maxToken {
		return ctx, SessionView{}, ErrNoSession
	}
	now := s.Clock.Now()
	var sess domain.Session
	usable := false
	err := s.Store.InTx(ctx, clinic, func(tx ports.Tx) error {
		found, ok, err := tx.SessionByToken(ctx, s.Secrets.HashSessionToken(token))
		if err != nil || !ok {
			return err
		}
		switch standing := found.Standing(now); standing {
		case domain.Live:
			if activity == UserAction {
				if err := tx.TouchSession(ctx, found.ID, now); err != nil {
					return err
				}
				found.LastSeenAt = now
			}
			sess, usable = found, true
		case domain.Over:
		default:
			_, err = tx.EndSession(ctx, found.ID, now, standing.ReasonEnded())
			return err // nil commits the ending
		}
		return nil
	})
	if err != nil {
		return ctx, SessionView{}, fmt.Errorf("identity: look up the session: %w", err)
	}
	if !usable {
		return ctx, SessionView{}, ErrNoSession
	}
	return authz.With(ctx, actorOf(sess)), SessionView{State: sess.State, IdleExpiresAt: sess.IdleExpiresAt(), ExpiresAt: sess.ExpiresAt}, nil
}

// session reads the session the actor in ctx stands for, inside tx, and checks it is still usable.
func (s *Service) session(ctx context.Context, tx ports.Tx) (domain.Session, error) {
	a, ok := authz.From(ctx)
	if !ok || a.Kind != principal.Patient || a.SessionID.IsZero() {
		return domain.Session{}, ErrNotPatient
	}
	sess, found, err := tx.SessionByID(ctx, a.SessionID)
	if err != nil {
		return domain.Session{}, err
	}
	if !found || sess.Standing(s.Clock.Now()) != domain.Live {
		return domain.Session{}, ErrNoSession
	}
	return sess, nil
}

// patientClinic is the clinic of the patient session in ctx.
func patientClinic(ctx context.Context) (ids.ID, error) {
	a, ok := authz.From(ctx)
	if !ok || a.Kind != principal.Patient || a.SessionID.IsZero() {
		return ids.ID{}, ErrNotPatient
	}
	return a.Clinic, nil
}

// SignOut ends the session of the actor in ctx.
func (s *Service) SignOut(ctx context.Context) error {
	clinic, err := patientClinic(ctx)
	if err != nil {
		return err
	}
	a, _ := authz.From(ctx)
	return s.Store.InTx(ctx, clinic, func(tx ports.Tx) error {
		_, err := tx.EndSession(ctx, a.SessionID, s.Clock.Now(), domain.EndSignOut)
		return err
	})
}

// VerifiedPhone is the phone number the session proved, for Intake to find or make the patient.
// It is opened with the clinic's key, so only this clinic's own session can read it.
func (s *Service) VerifiedPhone(ctx context.Context) (domain.Phone, error) {
	clinic, err := patientClinic(ctx)
	if err != nil {
		return "", err
	}
	var sealed []byte
	err = s.Store.InTx(ctx, clinic, func(tx ports.Tx) error {
		sess, err := s.session(ctx, tx)
		sealed = sess.PhoneEnc
		return err
	})
	if err != nil {
		return "", err
	}
	plain, err := s.Sealer.Open(ctx, clinic, sealed)
	if err != nil {
		return "", fmt.Errorf("identity: open the phone number: %w", err)
	}
	phone, ok := domain.NormalisePhone(string(plain))
	if !ok {
		return "", fmt.Errorf("identity: the stored phone number is not one")
	}
	return phone, nil
}

// DOBAttempt counts one try at a date of birth for the session's phone and says whether it may go
// ahead: five an hour (IF2). The count is for the phone across clinics, so trying several clinics
// does not multiply the tries. The sixth is refused, with how long to wait, and the first refusal
// of the hour alerts the clinic's admin.
func (s *Service) DOBAttempt(ctx context.Context) (allowed bool, retryAfter time.Duration, err error) {
	clinic, err := patientClinic(ctx)
	if err != nil {
		return false, 0, err
	}
	var phoneHash []byte
	err = s.Store.InTx(ctx, clinic, func(tx ports.Tx) error {
		sess, err := s.session(ctx, tx)
		phoneHash = sess.PhoneHash
		return err
	})
	if err != nil {
		return false, 0, err
	}
	key := hex.EncodeToString(phoneHash)
	v, err := s.limiter.Take(ctx, domain.Bucket{Scope: domain.ScopeDOBPhone, Key: key, Limits: s.Tuning.DOBLimits})
	if err != nil {
		return false, 0, err
	}
	if !v.Allowed {
		s.noteTrip(ctx, clinic, domain.ScopeDOBPhone, key)
		return false, v.RetryAfter(), nil
	}
	return true, 0, nil
}

// BindPatient ties the session in ctx to a patient, once Intake has matched the date of birth. A
// session already bound to the same patient is left alone; one bound to another patient, or that
// has ended, is refused. The actor in ctx is the one from before the binding, so the caller's own
// request still sees an unbound session; the patient's next request sees the bound one.
func (s *Service) BindPatient(ctx context.Context, patient ids.ID) error {
	if patient.IsZero() {
		return ErrBadInput
	}
	clinic, err := patientClinic(ctx)
	if err != nil {
		return err
	}
	return s.Store.InTx(ctx, clinic, func(tx ports.Tx) error {
		sess, err := s.session(ctx, tx)
		if err != nil {
			return err
		}
		if sess.State == domain.Bound {
			if sess.Patient == patient {
				return nil
			}
			return ErrAlreadyBound
		}
		bound, err := tx.BindSession(ctx, sess.ID, patient)
		if err != nil {
			return err
		}
		if !bound {
			return ErrAlreadyBound
		}
		return nil
	})
}

// EndSessionsFor ends every open session of a patient and records why (a phone change, a merge, an
// admin's or support's revocation). The clinic and the caller come from the principal in ctx, and
// the revocation is written to the audit trail under the caller's name. Sessions of the patient in
// another clinic are not touched.
func (s *Service) EndSessionsFor(ctx context.Context, patient ids.ID, why string) error {
	reason, ok := domain.ParseRevokeReason(why)
	if !ok {
		return ErrBadReason
	}
	p, ok := principal.From(ctx)
	if !ok || p.Clinic.IsZero() {
		return ErrNoClinic
	}
	return s.Store.InTx(ctx, p.Clinic, func(tx ports.Tx) error {
		ended, err := tx.EndPatientSessions(ctx, patient, s.Clock.Now(), reason)
		if err != nil || len(ended) == 0 {
			return err
		}
		return s.Audit.Record(ctx, tx.DB(), ports.FactSessionRevoked, ports.Subject{Kind: "patient", ID: patient}, string(reason))
	})
}

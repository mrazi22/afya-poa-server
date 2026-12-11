package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

func TestAStaffSessionIsUsableUntilIdleOrAbsoluteOrEnded(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	s := NewStaffSession(ids.New(), ids.New(), make([]byte, 32), now, now, true)
	for name, tc := range map[string]struct {
		at   time.Time
		want bool
	}{
		"just made":            {now, true},
		"29 minutes idle":      {now.Add(29 * time.Minute), true},
		"30 minutes idle":      {now.Add(30 * time.Minute), false},
		"before it was made":   {now.Add(-time.Second), true},
		"long after the limit": {now.Add(11 * time.Hour), false},
	} {
		if got := s.Usable(tc.at); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	busy := s
	busy.LastSeenAt = now.Add(9*time.Hour + 50*time.Minute)
	if busy.Usable(now.Add(10 * time.Hour)) {
		t.Error("a session used a moment ago is usable past the absolute limit")
	}
	if busy.Usable(now.Add(9*time.Hour+55*time.Minute)) != true {
		t.Error("a session used recently and inside the limit is not usable")
	}
	ended := s
	ended.Ended = true
	if ended.Usable(now) {
		t.Error("an ended session is usable")
	}
}

func TestMFAAtIsZeroWithoutASecondFactor(t *testing.T) {
	now := time.Now()
	if got := NewStaffSession(ids.New(), ids.New(), nil, now, now, false).MFAAt(); !got.IsZero() {
		t.Errorf("MFAAt = %v without a second factor", got)
	}
	if got := NewStaffSession(ids.New(), ids.New(), nil, now, now.Add(-time.Minute), true).MFAAt(); !got.Equal(now.Add(-time.Minute)) {
		t.Errorf("MFAAt = %v, want the authentication time", got)
	}
}

func TestAnInvitationIsUsableOnceAndForSevenDays(t *testing.T) {
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	i := NewInvitation(ids.New(), ids.New(), make([]byte, 32), Nurse, make([]byte, 32), ids.New(), now)
	if !i.Usable(now) || !i.Usable(now.Add(7*24*time.Hour-time.Second)) || i.Usable(now.Add(7*24*time.Hour)) {
		t.Error("an invitation does not last exactly seven days")
	}
	i.AcceptedAt = now
	if i.Usable(now) {
		t.Error("an accepted invitation is usable again")
	}
}

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{" Owner@Mercy.Example ": "owner@mercy.example", "a.b+c@x.co.ke": "a.b+c@x.co.ke"} {
		if got, err := NormalizeEmail(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "no-at", "a@b", "a b@c.com", "<a@b.com>", "Name <a@b.com>", "a@b.com, c@d.com", "x@@y.com", "a@b.com\nbcc: x@y.com"} {
		if _, err := NormalizeEmail(bad); !errors.Is(err, ErrBadEmail) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestARoleChangeFollowsTheRules(t *testing.T) {
	ok := []RoleChange{
		{}, {Roles: []Role{Owner, Admin, Doctor}}, {Roles: []Role{Nurse}, ClinicalAccess: true}, {Roles: []Role{Doctor}, ClinicWideClinical: true},
	}
	for _, c := range ok {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for _, c := range []RoleChange{
		{Roles: []Role{"boss"}}, {Roles: []Role{Doctor, Doctor}},
		{Roles: []Role{Doctor}, ClinicalAccess: true}, {Roles: []Role{Nurse}, ClinicWideClinical: true}, {ClinicalAccess: true},
	} {
		if err := c.Validate(); !errors.Is(err, ErrBadRoles) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestAClinicKeepsAnOwner(t *testing.T) {
	a, b := ids.New(), ids.New()
	for name, tc := range map[string]struct {
		owners []ids.ID
		person ids.ID
		roles  []Role
		want   bool
	}{
		"another owner remains":      {[]ids.ID{a, b}, a, nil, true},
		"the only owner removed":     {[]ids.ID{a}, a, nil, false},
		"the only owner demoted":     {[]ids.ID{a}, a, []Role{Admin, Doctor}, false},
		"the only owner stays":       {[]ids.ID{a}, a, []Role{Owner, Doctor}, true},
		"a non-owner is changed":     {[]ids.ID{a}, b, nil, true},
		"no owner at all, none made": {nil, a, []Role{Admin}, false},
		"no owner yet, one made":     {nil, a, []Role{Owner}, true},
	} {
		if got := OwnerSurvives(tc.owners, tc.person, tc.roles); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

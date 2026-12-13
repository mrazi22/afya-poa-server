package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
)

// This file holds the rules of platform content governance (design TC13, TC15, section 6): a sign-off
// is a person's recorded approval of one exact version of some content; content reaches the clinics
// only on a sign-off for exactly that version; a country opens for patients only on a sign-off; and the
// platform's own settings are a short, closed list.

// A SignoffKind says what a sign-off approves. The list is closed: the database refuses any other.
type SignoffKind string

// The kinds of content that can be approved and then released, and the two kinds of decision that can
// only be approved.
const (
	SignoffBaseForm            SignoffKind = "BASE_FORM"             // the base form and its red-flag rules
	SignoffSwahiliText         SignoffKind = "SWAHILI_TEXT"          // the Swahili text of patient-facing pages
	SignoffConsentText         SignoffKind = "CONSENT_TEXT"          // consent and privacy texts
	SignoffEmergencyNumbers    SignoffKind = "EMERGENCY_NUMBERS"     // the emergency numbers patients are shown
	SignoffReportTemplate      SignoffKind = "REPORT_TEMPLATE"       // the base report template
	SignoffControlledList      SignoffKind = "CONTROLLED_LIST"       // the starter controlled-medicines list
	SignoffMessageTemplates    SignoffKind = "MESSAGE_TEMPLATES"     // message and SMS templates
	SignoffReviewReplyGuidance SignoffKind = "REVIEW_REPLY_GUIDANCE" // the guidance for replying to reviews
	SignoffCountry             SignoffKind = "COUNTRY"               // opening a country to patients (not released)
	SignoffReviewsClearance    SignoffKind = "REVIEWS_CLEARANCE"     // the lawyer's clearance that opens reviews_allowed (not released)
)

// A SignerRole is the capacity a sign-off was given in.
type SignerRole string

// The people whose approvals the platform records. In v1 they sign outside the system and the operator
// records what they signed (TC13).
const (
	PhysicianAdviser   SignerRole = "PHYSICIAN_ADVISER"
	Lawyer             SignerRole = "LAWYER"
	BilingualClinician SignerRole = "BILINGUAL_CLINICIAN"
)

// Valid reports whether r is one of the roles.
func (r SignerRole) Valid() bool {
	switch r {
	case PhysicianAdviser, Lawyer, BilingualClinician:
		return true
	}
	return false
}

// contentKinds lists the kinds that are content, in the order the gates page shows them.
var contentKinds = []SignoffKind{
	SignoffBaseForm, SignoffSwahiliText, SignoffConsentText, SignoffEmergencyNumbers, SignoffReportTemplate,
	SignoffControlledList, SignoffMessageTemplates, SignoffReviewReplyGuidance,
}

// ContentKinds returns the kinds that can be released.
func ContentKinds() []SignoffKind { return append([]SignoffKind(nil), contentKinds...) }

// SignoffKinds returns every kind, content first.
func SignoffKinds() []SignoffKind {
	return append(ContentKinds(), SignoffCountry, SignoffReviewsClearance)
}

// Valid reports whether k is one of the kinds.
func (k SignoffKind) Valid() bool {
	for _, c := range SignoffKinds() {
		if k == c {
			return true
		}
	}
	return false
}

// Releasable reports whether k is content that clinics receive. A country or a clearance is a decision,
// approved but never released.
func (k SignoffKind) Releasable() bool {
	for _, c := range contentKinds {
		if k == c {
			return true
		}
	}
	return false
}

// Signers returns who may approve a kind (design D7: the adviser for safety content, the lawyer for
// consent texts, countries and the reviews clearance, a bilingual clinician for the Swahili text). A
// kind the code does not know has no signer.
func (k SignoffKind) Signers() []SignerRole {
	switch k {
	case SignoffBaseForm, SignoffEmergencyNumbers, SignoffReportTemplate, SignoffControlledList:
		return []SignerRole{PhysicianAdviser}
	case SignoffSwahiliText:
		return []SignerRole{BilingualClinician}
	case SignoffConsentText, SignoffCountry, SignoffReviewsClearance:
		return []SignerRole{Lawyer}
	case SignoffMessageTemplates:
		return []SignerRole{PhysicianAdviser, BilingualClinician}
	case SignoffReviewReplyGuidance:
		return []SignerRole{Lawyer, PhysicianAdviser}
	}
	return nil
}

// MaySign reports whether a person acting as role may approve this kind.
func (k SignoffKind) MaySign(role SignerRole) bool {
	for _, r := range k.Signers() {
		if r == role {
			return true
		}
	}
	return false
}

// A ContentHash is the SHA-256 of one exact version of some content.
type ContentHash [sha256.Size]byte

// HashOf returns the hash of content: what the owning module computes before asking for a sign-off.
func HashOf(content []byte) ContentHash { return sha256.Sum256(content) }

// String is the hash in lower-case hexadecimal, 64 characters.
func (h ContentHash) String() string { return hex.EncodeToString(h[:]) }

// ParseContentHash reads 64 hexadecimal characters, in either case.
func ParseContentHash(s string) (ContentHash, bool) {
	var h ContentHash
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != len(h) {
		return ContentHash{}, false
	}
	copy(h[:], b)
	return h, true
}

// ContentHashOf reads a hash from bytes of the right length.
func ContentHashOf(b []byte) (ContentHash, bool) {
	var h ContentHash
	if len(b) != len(h) {
		return ContentHash{}, false
	}
	copy(h[:], b)
	return h, true
}

// Errors of content governance.
var (
	// ErrNotSignedOff: no sign-off exists for exactly that content. If the content changed after it was
	// signed, this is the answer, and nothing releases.
	ErrNotSignedOff = errors.New("tenancy: no sign-off for exactly this content")
	// ErrAlreadySignedOff: this person's approval of this content is already recorded.
	ErrAlreadySignedOff = errors.New("tenancy: that sign-off is already recorded")
	// ErrAlreadyReleased: this version of the content was released before.
	ErrAlreadyReleased = errors.New("tenancy: that version was released already")
	// ErrNotReleasable: the kind is a decision, not content that clinics receive.
	ErrNotReleasable = errors.New("tenancy: that kind of sign-off is not released")
)

// A SignoffInput is a content sign-off as typed.
type ContentSignoffInput struct {
	Kind        string
	ContentRef  string // what the content is called, for example base_form v8
	ContentHash string // 64 hexadecimal characters
	Signer      string
	Role        string
	SignedOn    string // 2006-01-02
	Evidence    string // where the signed document is
}

// A ContentSignoff is a recorded approval.
type ContentSignoff struct {
	ID         ids.ID
	Kind       SignoffKind
	Ref        string
	Hash       ContentHash
	Signer     string
	Role       SignerRole
	SignedOn   time.Time // a date, UTC midnight
	Evidence   string
	RecordedBy ids.ID
	RecordedAt time.Time
}

// Clean checks a sign-off as typed. Everything wrong is reported at once.
func (in ContentSignoffInput) Clean(now time.Time) (ContentSignoff, error) {
	var problems []FieldError
	bad := func(field, reason string) { problems = append(problems, FieldError{Field: field, Reason: reason}) }
	s := ContentSignoff{
		Kind:     SignoffKind(strings.TrimSpace(in.Kind)),
		Role:     SignerRole(strings.TrimSpace(in.Role)),
		Ref:      text("content_ref", in.ContentRef, 120, true, bad),
		Signer:   text("signer", in.Signer, 120, true, bad),
		Evidence: text("evidence", in.Evidence, maxEvidence, true, bad),
	}
	if !s.Kind.Valid() {
		bad("kind", "is not a kind of content that can be signed off")
	}
	if !s.Role.Valid() {
		bad("role", "is PHYSICIAN_ADVISER, LAWYER or BILINGUAL_CLINICIAN")
	} else if s.Kind.Valid() && !s.Kind.MaySign(s.Role) {
		bad("role", fmt.Sprintf("a %s cannot approve %s", s.Role, s.Kind))
	}
	h, ok := ParseContentHash(in.ContentHash)
	if !ok {
		bad("content_hash", "is the SHA-256 of the content as 64 hexadecimal characters")
	}
	s.Hash = h
	d, err := time.Parse("2006-01-02", strings.TrimSpace(in.SignedOn))
	switch {
	case err != nil:
		bad("signed_on", "is a date such as 2026-12-01")
	case d.After(now.UTC().Add(24 * time.Hour)):
		bad("signed_on", "cannot be in the future")
	case d.Before(now.UTC().AddDate(-2, 0, 0)):
		bad("signed_on", "is more than two years old; ask for a fresh sign-off")
	default:
		s.SignedOn = d
	}
	if len(problems) > 0 {
		return ContentSignoff{}, &ValidationError{Fields: problems}
	}
	return s, nil
}

// A ContentRelease is one version of content that reached the clinics, and the sign-off it rested on.
type ContentRelease struct {
	ID         ids.ID
	Kind       SignoffKind
	Ref        string
	Hash       ContentHash
	SignoffID  ids.ID
	ReleasedBy ids.ID
	ReleasedAt time.Time
}

// ReleaseInput is a release as typed.
type ReleaseInput struct {
	Kind        string
	ContentRef  string
	ContentHash string
}

// Clean checks a release request. A kind that is a decision cannot be released.
func (in ReleaseInput) Clean() (SignoffKind, string, ContentHash, error) {
	var problems []FieldError
	bad := func(field, reason string) { problems = append(problems, FieldError{Field: field, Reason: reason}) }
	kind := SignoffKind(strings.TrimSpace(in.Kind))
	ref := text("content_ref", in.ContentRef, 120, true, bad)
	switch {
	case !kind.Valid():
		bad("kind", "is not a kind of content")
	case !kind.Releasable():
		bad("kind", "is a decision, not content that clinics receive")
	}
	h, ok := ParseContentHash(in.ContentHash)
	if !ok {
		bad("content_hash", "is the SHA-256 of the content as 64 hexadecimal characters")
	}
	if len(problems) > 0 {
		return "", "", ContentHash{}, &ValidationError{Fields: problems}
	}
	return kind, ref, h, nil
}

// --- Countries ----------------------------------------------------------------------------------------

// A CountryPolicy says whether patients of a country may use the platform.
type CountryPolicy struct {
	Country   string // ISO 3166-1 alpha-2, upper case
	Allowed   bool
	SignoffID ids.ID // the sign-off an allowed country rests on; zero when it is not allowed
	Version   int
	ChangedAt time.Time
}

// CountryRef is the content reference of a country sign-off: the sign-off approves opening exactly this
// country, so one for another country does not count.
func CountryRef(country string) string { return "country:" + country }

// CleanCountry checks an ISO 3166-1 alpha-2 code and returns it in upper case.
func CleanCountry(s string) (string, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if len(s) != 2 {
		return "", false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return "", false
		}
	}
	return s, true
}

// --- Platform settings --------------------------------------------------------------------------------

// The platform settings. The list is closed: an unknown key is refused everywhere.
const (
	SettingReviewsAllowed    = "reviews_allowed"    // the lawyer's clearance opened reviews
	SettingInvoiceDueDays    = "invoice_due_days"   // days from issue to due date for new invoices
	SettingMaintenanceBanner = "maintenance_banner" // a notice shown to every clinic's staff, empty for none
)

// MaxMaintenanceBanner is the longest maintenance notice.
const MaxMaintenanceBanner = 200

// The range of invoice_due_days.
const (
	MinInvoiceDueDays = 1
	MaxInvoiceDueDays = 60
)

// SettingKeys lists every platform setting, the real-data gate first.
func SettingKeys() []string {
	return []string{SettingRealDataAllowed, SettingReviewsAllowed, SettingInvoiceDueDays, SettingMaintenanceBanner}
}

// SettingDefault is what a setting is while nobody has changed it, and whether the key exists.
func SettingDefault(key string) (string, bool) {
	switch key {
	case SettingRealDataAllowed, SettingReviewsAllowed:
		return "false", true
	case SettingInvoiceDueDays:
		return strconv.Itoa(DueDays), true
	case SettingMaintenanceBanner:
		return "", true
	}
	return "", false
}

// SettingNeedsSignoff returns the kind of sign-off a setting needs to take this value, if it needs one.
// Closing a switch needs nothing: it only restricts.
func SettingNeedsSignoff(key, value string) (SignoffKind, bool) {
	if key == SettingReviewsAllowed && value == "true" {
		return SignoffReviewsClearance, true
	}
	return "", false
}

// ReviewsRef is the content reference of the reviews clearance: it approves opening this switch.
const ReviewsRef = SettingReviewsAllowed

// CleanSetting checks the value a generic setting is given and returns it in its stored form. The
// real-data gate is not here: it has its own two sign-offs and typed phrase.
func CleanSetting(key, value string) (string, error) {
	var problems []FieldError
	bad := func(field, reason string) { problems = append(problems, FieldError{Field: field, Reason: reason}) }
	value = strings.TrimSpace(value)
	switch key {
	case SettingReviewsAllowed:
		if value != "true" && value != "false" {
			bad("value", "must be true or false")
		}
	case SettingInvoiceDueDays:
		n, err := strconv.Atoi(value)
		if err != nil || n < MinInvoiceDueDays || n > MaxInvoiceDueDays || strconv.Itoa(n) != value {
			bad("value", fmt.Sprintf("must be a whole number of days from %d to %d", MinInvoiceDueDays, MaxInvoiceDueDays))
		}
	case SettingMaintenanceBanner:
		value = text("value", value, MaxMaintenanceBanner, false, bad)
	default:
		bad("key", "is not a platform setting")
	}
	if len(problems) > 0 {
		return "", &ValidationError{Fields: problems}
	}
	return value, nil
}

// DueDaysOf reads the invoice_due_days setting as stored; a value that is missing or outside its range
// is the default, so a damaged row cannot give an invoice no due date.
func DueDaysOf(value string) int {
	n, err := strconv.Atoi(value)
	if err != nil || n < MinInvoiceDueDays || n > MaxInvoiceDueDays {
		return DueDays
	}
	return n
}

// --- Events -------------------------------------------------------------------------------------------

// The events of content governance. They are the platform's, not a clinic's: ids, kinds and hashes, no
// names. The owning module of each kind of content hears content.released and publishes.
const (
	EventSignoffRecorded = "signoff.recorded"
	EventContentReleased = "content.released"
	EventCountryEnabled  = "country.enabled"
	EventCountryDisabled = "country.disabled"
	EventSettingChanged  = "platform.setting_changed"
)

// SignoffRecordedEvent is the payload of signoff.recorded.
type SignoffRecordedEvent struct {
	SignoffID ids.ID      `json:"signoff_id"`
	Kind      SignoffKind `json:"kind"`
	Ref       string      `json:"content_ref"`
	Hash      string      `json:"content_hash"`
	Role      SignerRole  `json:"role"`
}

// ContentReleasedEvent is the payload of content.released.
type ContentReleasedEvent struct {
	ReleaseID ids.ID      `json:"release_id"`
	Kind      SignoffKind `json:"kind"`
	Ref       string      `json:"content_ref"`
	Hash      string      `json:"content_hash"`
	SignoffID ids.ID      `json:"signoff_id"`
}

// CountryEvent is the payload of country.enabled and country.disabled.
type CountryEvent struct {
	Country   string `json:"country"`
	SignoffID string `json:"signoff_id,omitempty"`
	Version   int    `json:"version"`
}

// SettingChangedEvent is the payload of platform.setting_changed. The value is in the event for the
// settings that are public to modules (all but a maintenance notice's words, which a module reads).
type SettingChangedEvent struct {
	Key     string `json:"key"`
	Version int    `json:"version"`
}

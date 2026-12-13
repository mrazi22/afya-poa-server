package http

import (
	"context"
	"net/http"
	"strconv"

	"github.com/mrazi22/afya-poa-server/internal/platform/httpx"
	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/app"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/domain"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// ContentService is what the console's content-governance endpoints need. *app.Console is one.
type ContentService interface {
	RecordSignoff(ctx context.Context, in domain.ContentSignoffInput) (domain.ContentSignoff, error)
	ReleaseContent(ctx context.Context, in domain.ReleaseInput) (domain.ContentRelease, error)
	SetCountry(ctx context.Context, country string, allowed bool, signoff ids.ID) (domain.CountryPolicy, bool, error)
	SetSetting(ctx context.Context, key, value string, signoff ids.ID) (ports.SettingValue, bool, error)
	Setting(ctx context.Context, key string) (ports.SettingValue, error)
	Gates(ctx context.Context) (app.Gates, error)
	Signoffs(ctx context.Context, kind domain.SignoffKind) ([]domain.ContentSignoff, error)
}

var _ ContentService = (*app.Console)(nil)

type signoffOut struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	ContentRef string `json:"content_ref"`
	Hash       string `json:"content_hash"`
	Signer     string `json:"signer"`
	Role       string `json:"role"`
	SignedOn   string `json:"signed_on"`
	Evidence   string `json:"evidence"`
	RecordedAt string `json:"recorded_at"`
}

func signoffJSONOf(s domain.ContentSignoff) signoffOut {
	return signoffOut{s.ID.String(), string(s.Kind), s.Ref, s.Hash.String(), s.Signer, string(s.Role), day(s.SignedOn), s.Evidence, stamp(s.RecordedAt)}
}

func releaseJSONOf(r domain.ContentRelease) map[string]any {
	return map[string]any{
		"id": r.ID.String(), "kind": string(r.Kind), "content_ref": r.Ref, "content_hash": r.Hash.String(),
		"signoff_id": r.SignoffID.String(), "released_at": stamp(r.ReleasedAt),
	}
}

func countryJSONOf(p domain.CountryPolicy) map[string]any {
	out := map[string]any{"country": p.Country, "allowed": p.Allowed, "version": p.Version}
	if !p.SignoffID.IsZero() {
		out["signoff_id"] = p.SignoffID.String()
	}
	if !p.ChangedAt.IsZero() {
		out["changed_at"] = stamp(p.ChangedAt)
	}
	return out
}

func settingJSONOf(v ports.SettingValue) map[string]any {
	out := map[string]any{"key": v.Key, "value": v.Value, "version": v.Version, "is_default": !v.Set}
	if v.Set {
		out["changed_at"] = stamp(v.ChangedAt)
	}
	return out
}

type signoffBodyIn struct {
	Kind       string `json:"kind"`
	ContentRef string `json:"content_ref"`
	Hash       string `json:"content_hash"`
	Signer     string `json:"signer"`
	Role       string `json:"role"`
	SignedOn   string `json:"signed_on"`
	Evidence   string `json:"evidence"`
}

// recordSignoff records the approval of one exact version of some content.
func (h *console) recordSignoff(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var b signoffBodyIn
	if !decode(w, r, &b) {
		return
	}
	s, err := h.svc.RecordSignoff(r.Context(), domain.ContentSignoffInput{
		Kind: b.Kind, ContentRef: b.ContentRef, ContentHash: b.Hash, Signer: b.Signer, Role: b.Role, SignedOn: b.SignedOn, Evidence: b.Evidence,
	})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, signoffJSONOf(s))
}

// signoffs lists a kind's sign-offs, newest first.
func (h *console) signoffs(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	list, err := h.svc.Signoffs(r.Context(), domain.SignoffKind(r.URL.Query().Get("kind")))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]signoffOut, 0, len(list))
	for _, s := range list {
		out = append(out, signoffJSONOf(s))
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"signoffs": out})
}

type releaseBody struct {
	ContentRef string `json:"content_ref"`
	Hash       string `json:"content_hash"`
}

// release lets a signed version of content reach the clinics.
func (h *console) release(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var b releaseBody
	if !decode(w, r, &b) {
		return
	}
	rel, err := h.svc.ReleaseContent(r.Context(), domain.ReleaseInput{Kind: r.PathValue("kind"), ContentRef: b.ContentRef, ContentHash: b.Hash})
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusCreated, releaseJSONOf(rel))
}

type countryBody struct {
	Allowed   *bool  `json:"allowed"`
	SignoffID string `json:"signoff_id"`
}

// setCountry opens a country to patients on a sign-off, or closes it.
func (h *console) setCountry(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	var b countryBody
	if !decode(w, r, &b) {
		return
	}
	if b.Allowed == nil {
		h.invalid(w, r, &domain.ValidationError{Fields: []domain.FieldError{{Field: "allowed", Reason: "must be true or false"}}})
		return
	}
	signoff, bad := optionalID(b.SignoffID)
	if bad {
		h.invalid(w, r, &domain.ValidationError{Fields: []domain.FieldError{{Field: "signoff_id", Reason: "is not an id"}}})
		return
	}
	p, changed, err := h.svc.SetCountry(r.Context(), r.PathValue("cc"), *b.Allowed, signoff)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := countryJSONOf(p)
	out["changed"] = changed
	noStore(w)
	httpx.JSON(w, http.StatusOK, out)
}

func optionalID(s string) (ids.ID, bool) {
	if s == "" {
		return ids.ID{}, false
	}
	id, err := ids.Parse(s)
	return id, err != nil
}

// genericSetting reads a platform setting other than the real-data gate.
func (h *console) genericSetting(w http.ResponseWriter, r *http.Request) {
	v, err := h.svc.Setting(r.Context(), r.PathValue("key"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, settingJSONOf(v))
}

// setGenericSetting changes a platform setting other than the real-data gate.
func (h *console) setGenericSetting(w http.ResponseWriter, r *http.Request, b settingBody) {
	signoff, bad := optionalID(b.SignoffID)
	if bad {
		h.invalid(w, r, &domain.ValidationError{Fields: []domain.FieldError{{Field: "signoff_id", Reason: "is not an id"}}})
		return
	}
	v, changed, err := h.svc.SetSetting(r.Context(), r.PathValue("key"), b.Value, signoff)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := settingJSONOf(v)
	out["changed"] = changed
	noStore(w)
	httpx.JSON(w, http.StatusOK, out)
}

// gates shows every gate between the platform and real patients in one view.
func (h *console) gates(w http.ResponseWriter, r *http.Request, _ app.OperatorView) {
	g, err := h.svc.Gates(r.Context())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	realData := map[string]any{"key": domain.SettingRealDataAllowed, "value": strconv.FormatBool(g.RealData.Open), "version": g.RealData.Version}
	if g.RealData.Version > 0 {
		realData["changed_at"] = stamp(g.RealData.ChangedAt)
	}
	settings := make([]map[string]any, 0, len(g.Settings))
	for _, s := range g.Settings {
		settings = append(settings, settingJSONOf(s))
	}
	countries := make([]map[string]any, 0, len(g.Countries))
	for _, c := range g.Countries {
		countries = append(countries, countryJSONOf(c))
	}
	kinds := make([]map[string]any, 0, len(g.Kinds))
	for _, k := range g.Kinds {
		signers := make([]string, 0, len(k.Signers))
		for _, s := range k.Signers {
			signers = append(signers, string(s))
		}
		signoffs := make([]signoffOut, 0, len(k.Signoffs))
		for _, s := range k.Signoffs {
			signoffs = append(signoffs, signoffJSONOf(s))
		}
		pending := make([]signoffOut, 0, len(k.Pending))
		for _, s := range k.Pending {
			pending = append(pending, signoffJSONOf(s))
		}
		releases := make([]map[string]any, 0, len(k.Releases))
		for _, rel := range k.Releases {
			releases = append(releases, releaseJSONOf(rel))
		}
		kinds = append(kinds, map[string]any{
			"kind": string(k.Kind), "signers": signers, "releasable": k.Releasable,
			"signoffs": signoffs, "releases": releases, "signed_not_released": pending,
		})
	}
	noStore(w)
	httpx.JSON(w, http.StatusOK, map[string]any{"real_data": realData, "settings": settings, "countries": countries, "content": kinds})
}

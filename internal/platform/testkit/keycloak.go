package testkit

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A browser stand-in for the development Keycloak (`task up:keycloak`), for the opt-in tests that
// run real sign-ins against it.

// DevOTPSecret is the one-time-password secret of the development realms' test users (see
// deploy/dev/keycloak/gen_realms.py). It is published on purpose and protects nothing.
const DevOTPSecret = "afya-dev-only-totp-secret"

// KeycloakBase returns the development Keycloak's address from TEST_KEYCLOAK_URL and skips the test
// when it is not set.
func KeycloakBase(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TEST_KEYCLOAK_URL")
	if base == "" {
		t.Skip("TEST_KEYCLOAK_URL is not set (task up:keycloak starts the development Keycloak)")
	}
	return strings.TrimRight(base, "/")
}

// TOTP computes the one-time password for secret at the given time.
func TOTP(secret string, at time.Time) string {
	mac := hmac.New(sha1.New, []byte(secret))
	var c [8]byte
	binary.BigEndian.PutUint64(c[:], uint64(at.Unix()/30))
	mac.Write(c[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[off]&0x7f)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])) % 1000000
	return fmt.Sprintf("%06d", code)
}

var (
	formTag   = regexp.MustCompile(`(?s)<form[^>]*>`)
	actionRe  = regexp.MustCompile(`action="([^"]+)"`)
	idAttrRe  = regexp.MustCompile(`id="([^"]+)"`)
	errorText = regexp.MustCompile(`(?s)kc-feedback-text[^>]*>(.*?)<`)
)

// formAction finds the action of the form whose id is given.
func formAction(t *testing.T, page, id string) string {
	t.Helper()
	for _, tag := range formTag.FindAllString(page, -1) {
		if m := idAttrRe.FindStringSubmatch(tag); m != nil && m[1] == id {
			if a := actionRe.FindStringSubmatch(tag); a != nil {
				return html.UnescapeString(a[1])
			}
		}
	}
	msg := ""
	if m := errorText.FindStringSubmatch(page); m != nil {
		msg = strings.TrimSpace(m[1])
	}
	t.Fatalf("no form %q on the page (feedback %q)", id, msg)
	return ""
}

// KeycloakSignIn plays a browser: it opens authURL, submits the password and then the one-time
// password, and returns the callback's query (code and state) when Keycloak redirects to a
// URL starting with redirectURI. It leaves the cookies of that visit in the returned jar so a test can
// carry them on.
func KeycloakSignIn(t *testing.T, authURL, redirectURI, user, password string) url.Values {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	var landed *url.URL
	c := &http.Client{Jar: jar, Timeout: 20 * time.Second, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(req.URL.String(), redirectURI) {
			landed = req.URL
			return http.ErrUseLastResponse
		}
		return nil
	}}
	body := func(resp *http.Response) string {
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	resp, err := c.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	page := body(resp)
	resp, err = c.PostForm(formAction(t, page, "kc-form-login"), url.Values{"username": {user}, "password": {password}, "credentialId": {""}})
	if err != nil {
		t.Fatal(err)
	}
	page = body(resp)
	if landed != nil {
		t.Fatal("Keycloak signed the user in with a password alone: the realm's flow does not ask for the second factor")
	}
	action := formAction(t, page, "kc-otp-login-form")
	for attempt := 0; attempt < 2; attempt++ {
		resp, err = c.PostForm(action, url.Values{"otp": {TOTP(DevOTPSecret, time.Now())}, "login": {"Sign In"}})
		if err != nil {
			t.Fatal(err)
		}
		page = body(resp)
		if landed != nil {
			return landed.Query()
		}
		// A code can be used once; if this window's was used by an earlier test, wait for the next.
		action = formAction(t, page, "kc-otp-login-form")
		time.Sleep(time.Duration(31-time.Now().Unix()%30) * time.Second)
	}
	t.Fatal("the one-time password was refused twice")
	return nil
}

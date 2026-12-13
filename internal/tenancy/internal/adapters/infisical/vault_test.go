package infisical_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/platform/ids"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/infisical"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// fakeInfisical answers the few calls the adapter makes as the public documentation describes them.
// It is written from the documentation, not from a running server: these tests show the adapter
// does what it means to, not that Infisical answers as the fake does. TEST_INFISICAL_URL (see
// real_test.go) is the check against a real one.
type fakeInfisical struct {
	mu        sync.Mutex
	secrets   map[string]string
	logins    atomic.Int32
	expireAll bool     // answer 401 once to every token, to prove the adapter logs in again
	failPost  int      // answer this status to a create instead of making it
	seen      []string // every URL, to prove the key is never in one
	posts     atomic.Int32
	failDel   int               // answer this status to a delete instead of making it
	deleted   []string          // the names that were deleted
	delBody   map[string]string // what the last delete said about the scope
}

func (f *fakeInfisical) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.seen = append(f.seen, r.URL.String())
		write := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		if r.URL.Path == "/api/v1/auth/universal-auth/login" {
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["clientId"] != "id" || in["clientSecret"] != "secret" {
				write(401, map[string]string{"message": "bad login"})
				return
			}
			n := f.logins.Add(1)
			write(200, map[string]any{"accessToken": "tok" + string(rune('0'+n)), "expiresIn": 7200, "tokenType": "Bearer"})
			return
		}
		if f.expireAll && r.Header.Get("Authorization") == "Bearer tok1" {
			write(401, map[string]string{"message": "expired"})
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer tok") {
			write(401, map[string]string{"message": "no token"})
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/api/v3/secrets/raw/")
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("workspaceId") != "proj" || r.URL.Query().Get("environment") != "prod" || r.URL.Query().Get("secretPath") != "/keys" {
				write(400, map[string]string{"message": "wrong scope"})
				return
			}
			v, ok := f.secrets[name]
			if !ok {
				write(404, map[string]string{"message": "Secret with name '" + name + "' not found", "error": "NotFound"})
				return
			}
			write(200, map[string]any{"secret": map[string]string{"secretKey": name, "secretValue": v}})
		case http.MethodPost:
			f.posts.Add(1)
			b, _ := io.ReadAll(r.Body)
			var in map[string]string
			_ = json.Unmarshal(b, &in)
			if f.failPost != 0 {
				write(f.failPost, map[string]string{"message": "refused " + in["secretValue"]})
				return
			}
			if _, dup := f.secrets[name]; dup {
				write(400, map[string]string{"message": "already exists"})
				return
			}
			if in["workspaceId"] != "proj" || in["environment"] != "prod" || in["secretPath"] != "/keys" {
				write(400, map[string]string{"message": "wrong scope"})
				return
			}
			f.secrets[name] = in["secretValue"]
			write(200, map[string]any{"secret": map[string]string{"secretKey": name}})
		case http.MethodDelete:
			b, _ := io.ReadAll(r.Body)
			var in map[string]string
			_ = json.Unmarshal(b, &in)
			f.delBody = in
			if f.failDel != 0 {
				write(f.failDel, map[string]string{"message": "refused"})
				return
			}
			if in["workspaceId"] != "proj" || in["environment"] != "prod" || in["secretPath"] != "/keys" {
				write(400, map[string]string{"message": "wrong scope"})
				return
			}
			if _, ok := f.secrets[name]; !ok {
				// The words the real server uses for a delete (seen against a local Infisical).
				write(404, map[string]string{"message": "Secret not found", "error": "NotFound"})
				return
			}
			delete(f.secrets, name)
			f.deleted = append(f.deleted, name)
			write(200, map[string]any{"secret": map[string]string{"secretKey": name}})
		default:
			write(405, nil)
		}
	})
}

func newVault(t *testing.T, f *fakeInfisical) *infisical.Vault {
	t.Helper()
	f.secrets = map[string]string{}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	v, err := infisical.New(infisical.Config{BaseURL: srv.URL, ClientID: "id", ClientSecret: "secret", ProjectID: "proj", Environment: "prod", SecretPath: "/keys"})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestACreatedKeyIs32BytesAndReadsBack(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	ctx, c := context.Background(), ids.New()
	if _, err := v.Get(ctx, c, 1); !errors.Is(err, ports.ErrKeyNotFound) {
		t.Fatalf("before: %v", err)
	}
	if err := v.Create(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	k, err := v.Get(ctx, c, 1)
	if err != nil || len(k) != 32 {
		t.Fatalf("Get = %d bytes, %v", len(k), err)
	}
	if _, ok := f.secrets[infisical.SecretName(c, 1)]; !ok || !strings.HasPrefix(infisical.SecretName(c, 1), "CLINIC_KEY_") || strings.Contains(infisical.SecretName(c, 1), "-") {
		t.Errorf("secrets = %v, name %s", f.secrets, infisical.SecretName(c, 1))
	}
	for _, u := range f.seen {
		if strings.Contains(u, f.secrets[infisical.SecretName(c, 1)]) {
			t.Errorf("the key is in a URL: %s", u)
		}
	}
	if _, err := v.Get(ctx, c, 2); !errors.Is(err, ports.ErrKeyNotFound) {
		t.Errorf("another version: %v", err)
	}
}

func TestCreatingTwiceKeepsTheFirstKeyAndAsksOnce(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	ctx, c := context.Background(), ids.New()
	if err := v.Create(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	first, _ := v.Get(ctx, c, 1)
	if err := v.Create(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	again, _ := v.Get(ctx, c, 1)
	if string(first) != string(again) || f.posts.Load() != 1 {
		t.Errorf("the key changed or was created %d times", f.posts.Load())
	}
}

func TestManyCreatesAtOnceLeaveOneKeyAndNoErrors(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	ctx, c := context.Background(), ids.New()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := v.Create(ctx, c, 1); err != nil {
				t.Errorf("Create: %v", err)
			}
		}()
	}
	wg.Wait()
	if len(f.secrets) != 1 {
		t.Errorf("%d secrets", len(f.secrets))
	}
}

// Other 404s the real server gives are not "the key does not exist": an unknown route, an environment
// or folder that is missing, a wrong project. Reading them as a missing key would make Create write
// into the wrong place or hide a setup mistake.
func TestADifferentNotFoundIsAnErrorNotAMissingKey(t *testing.T) {
	for name, msg := range map[string]string{
		"route":       "Route GET:/api/v3/secrets/raw/X not found",
		"environment": "Folder with path '/' in environment with slug 'nosuch' not found",
		"project":     "Project with ID '0' not found during bot lookup. Are you sure you are using the correct project ID?",
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/login") {
					_, _ = w.Write([]byte(`{"accessToken":"tok1","expiresIn":3600}`))
					return
				}
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"message":` + strconv.Quote(msg) + `}`))
			}))
			defer srv.Close()
			v, err := infisical.New(infisical.Config{BaseURL: srv.URL, ClientID: "c", ClientSecret: "s", ProjectID: "proj", Environment: "prod", SecretPath: "/keys"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := v.Get(context.Background(), ids.New(), 1); err == nil || errors.Is(err, ports.ErrKeyNotFound) {
				t.Errorf("Get = %v, want an error that is not ErrKeyNotFound", err)
			}
			if err := v.Create(context.Background(), ids.New(), 1); err == nil {
				t.Error("Create wrote a key although the place it would go is not there")
			}
		})
	}
}

func TestALostRaceIsASuccessAndARealRefusalIsNotAndNeverShowsTheKey(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	ctx, c := context.Background(), ids.New()
	f.failPost = 500
	err := v.Create(ctx, c, 1)
	if err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("a refused create: %v", err)
	}
	if strings.Contains(err.Error(), "refused ") && len(err.Error()) > 200 {
		t.Errorf("the server's text was echoed: %v", err)
	}
	// The key someone else made in the meantime counts.
	f.secrets[infisical.SecretName(c, 1)] = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="
	if err := v.Create(ctx, c, 1); err != nil {
		t.Errorf("the key exists, Create should succeed: %v", err)
	}
}

func TestAnExpiredTokenIsRenewedOnce(t *testing.T) {
	f := &fakeInfisical{expireAll: true}
	v := newVault(t, f)
	if err := v.Create(context.Background(), ids.New(), 1); err != nil {
		t.Fatal(err)
	}
	if f.logins.Load() != 2 {
		t.Errorf("%d logins, want 2", f.logins.Load())
	}
}

func TestATokenIsReusedAcrossCalls(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	for range 3 {
		_, _ = v.Get(context.Background(), ids.New(), 1)
	}
	if f.logins.Load() != 1 {
		t.Errorf("%d logins for three reads", f.logins.Load())
	}
}

func TestABadKeyInTheStoreIsRefused(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	c := ids.New()
	for _, bad := range []string{"not base64 !!", "c2hvcnQ="} { // "short"
		f.secrets[infisical.SecretName(c, 1)] = bad
		if _, err := v.Get(context.Background(), c, 1); err == nil || errors.Is(err, ports.ErrKeyNotFound) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := v.Get(context.Background(), c, 0); !errors.Is(err, ports.ErrKeyNotFound) {
		t.Errorf("version 0: %v", err)
	}
}

func TestConfigurationIsChecked(t *testing.T) {
	ok := infisical.Config{BaseURL: "https://infisical.example", ClientID: "a", ClientSecret: "b", ProjectID: "c", Environment: "prod"}
	if _, err := infisical.New(ok); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*infisical.Config){
		"http to a remote host": func(c *infisical.Config) { c.BaseURL = "http://infisical.example" },
		"no address":            func(c *infisical.Config) { c.BaseURL = "" },
		"no secret":             func(c *infisical.Config) { c.ClientSecret = "" },
		"no project":            func(c *infisical.Config) { c.ProjectID = "" },
		"no environment":        func(c *infisical.Config) { c.Environment = "" },
	} {
		c := ok
		mod(&c)
		if _, err := infisical.New(c); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	local := ok
	local.BaseURL = "http://localhost:8080"
	if _, err := infisical.New(local); err != nil {
		t.Errorf("localhost over http: %v", err)
	}
}

func TestDestroyingAKeyDeletesOnlyThatVersionAndAMissingKeyIsAlreadyGone(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	ctx, c, other := context.Background(), ids.New(), ids.New()
	for _, k := range []struct {
		clinic  ids.ID
		version int
	}{{c, 1}, {c, 2}, {other, 1}} {
		if err := v.Create(ctx, k.clinic, k.version); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.Destroy(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Get(ctx, c, 1); !errors.Is(err, ports.ErrKeyNotFound) {
		t.Errorf("the destroyed key reads back: %v", err)
	}
	if _, err := v.Get(ctx, c, 2); err != nil {
		t.Errorf("another version of the clinic was destroyed: %v", err)
	}
	if _, err := v.Get(ctx, other, 1); err != nil {
		t.Errorf("another clinic's key was destroyed: %v", err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != infisical.SecretName(c, 1) {
		t.Errorf("deleted %v", f.deleted)
	}
	if f.delBody["workspaceId"] != "proj" || f.delBody["environment"] != "prod" || f.delBody["secretPath"] != "/keys" || f.delBody["type"] != "shared" {
		t.Errorf("the delete said %v", f.delBody)
	}
	// Doing it again is success: what was wanted is true.
	if err := v.Destroy(ctx, c, 1); err != nil {
		t.Errorf("destroying a key that is gone: %v", err)
	}
	if err := v.Destroy(ctx, c, 2); err != nil {
		t.Fatal(err)
	}
	if err := v.Destroy(ctx, c, 0); err == nil {
		t.Error("version 0 was accepted")
	}
	for _, u := range f.seen {
		if strings.Contains(u, "secretValue") {
			t.Errorf("a value is in a URL: %s", u)
		}
	}
}

func TestADestroyThatIsNotSureTheKeyIsGoneIsAnError(t *testing.T) {
	f := &fakeInfisical{}
	v := newVault(t, f)
	ctx, c := context.Background(), ids.New()
	if err := v.Create(ctx, c, 1); err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{400, 401, 403, 500, 503} {
		f.failDel = code
		err := v.Destroy(ctx, c, 1)
		if err == nil || !strings.Contains(err.Error(), strconv.Itoa(code)) {
			t.Errorf("status %d: %v", code, err)
		}
	}
	f.failDel = 0
	if _, err := v.Get(ctx, c, 1); err != nil {
		t.Errorf("the key went missing though no delete succeeded: %v", err)
	}
}

func TestANotFoundThatIsNotAMissingSecretIsNotAnAlreadyDestroyedKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/universal-auth/login" {
			_, _ = w.Write([]byte(`{"accessToken":"tok1","expiresIn":7200,"tokenType":"Bearer"}`))
			return
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"message":"Environment with slug 'prod' not found"}`))
	}))
	defer srv.Close()
	v, err := infisical.New(infisical.Config{BaseURL: srv.URL, ClientID: "id", ClientSecret: "secret", ProjectID: "proj", Environment: "prod", SecretPath: "/keys"})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Destroy(context.Background(), ids.New(), 1); err == nil {
		t.Error("a missing environment read as a destroyed key: the key may still be there")
	}
}

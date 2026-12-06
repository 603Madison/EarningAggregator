package api

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/603madison/earningaggregator/internal/auth"
	"github.com/603madison/earningaggregator/internal/secrets"
	"github.com/603madison/earningaggregator/internal/store"
)

const goodPassword = "correct horse battery"

// clock is a settable time source, so no test sleeps.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fixture struct {
	t   *testing.T
	srv *server
	clk *clock
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	box, err := secrets.OpenBox(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatalf("OpenBox: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "earnings.db"), box)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	clk := &clock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
	return &fixture{t: t, clk: clk, srv: newServer(Deps{
		Store: st,
		Auth:  auth.NewService(st, clk.Now),
		Now:   clk.Now,
	})}
}

// do sends one request. body may be a string (sent as is) or any value (sent
// as JSON); cookie, when set, is the ea_session value.
func (f *fixture) do(method, path string, body any, cookie string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.doReq(method, path, body, cookie, nil)
}

func (f *fixture) doReq(method, path string, body any, cookie string, edit func(*http.Request)) *httptest.ResponseRecorder {
	f.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			f.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "ea_session", Value: cookie})
	}
	if edit != nil {
		edit(req)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

func (f *fixture) setup() string {
	f.t.Helper()
	rec := f.do("POST", "/api/setup", map[string]string{"password": goodPassword}, "")
	if rec.Code != http.StatusOK {
		f.t.Fatalf("setup status %d: %s", rec.Code, rec.Body)
	}
	return sessionCookie(f.t, rec).Value
}

func (f *fixture) login(password string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do("POST", "/api/login", map[string]string{"password": password}, "")
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == "ea_session" {
			return c
		}
	}
	t.Fatalf("no ea_session cookie in %v", rec.Result().Header["Set-Cookie"])
	return nil
}

func wantJSON(t *testing.T, rec *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var got, exp any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if err := json.Unmarshal([]byte(want), &exp); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(got)
	eb, _ := json.Marshal(exp)
	if string(gb) != string(eb) {
		t.Errorf("body = %s, want %s", gb, eb)
	}
}

func TestHealthNeedsNoLogin(t *testing.T) {
	f := newFixture(t)
	wantJSON(t, f.do("GET", "/api/health", nil, ""), 200, `{"ok":true}`)
	f.setup()
	wantJSON(t, f.do("GET", "/api/health", nil, ""), 200, `{"ok":true}`)
}

func TestMeReflectsEachState(t *testing.T) {
	f := newFixture(t)

	wantJSON(t, f.do("GET", "/api/me", nil, ""), 200, `{"setupDone":false,"authenticated":false}`)

	tok := f.setup()
	wantJSON(t, f.do("GET", "/api/me", nil, tok), 200, `{"setupDone":true,"authenticated":true}`)
	wantJSON(t, f.do("GET", "/api/me", nil, ""), 200, `{"setupDone":true,"authenticated":false}`)
	wantJSON(t, f.do("GET", "/api/me", nil, "forged-token"), 200, `{"setupDone":true,"authenticated":false}`)

	f.do("POST", "/api/logout", nil, tok)
	wantJSON(t, f.do("GET", "/api/me", nil, tok), 200, `{"setupDone":true,"authenticated":false}`)

	tok2 := sessionCookie(t, f.login(goodPassword)).Value
	wantJSON(t, f.do("GET", "/api/me", nil, tok2), 200, `{"setupDone":true,"authenticated":true}`)

	f.clk.Advance(auth.SessionTTL)
	wantJSON(t, f.do("GET", "/api/me", nil, tok2), 200, `{"setupDone":true,"authenticated":false}`)
}

func TestSetupWorksOnce(t *testing.T) {
	f := newFixture(t)

	rec := f.do("POST", "/api/setup", map[string]string{"password": goodPassword}, "")
	wantJSON(t, rec, 200, `{"setupDone":true,"authenticated":true}`)
	if tok := sessionCookie(t, rec).Value; tok == "" {
		t.Fatal("setup should sign the owner in")
	}

	rec = f.do("POST", "/api/setup", map[string]string{"password": "another long password"}, "")
	wantJSON(t, rec, 409, `{"error":"an admin password is already set"}`)
	if len(rec.Result().Cookies()) != 0 {
		t.Error("a refused setup must not set a cookie")
	}
	// The refused attempt did not replace the password.
	if rec := f.login(goodPassword); rec.Code != 200 {
		t.Errorf("original password no longer works: %d %s", rec.Code, rec.Body)
	}
}

func TestSetupRejectsBadInput(t *testing.T) {
	f := newFixture(t)

	short := f.do("POST", "/api/setup", map[string]string{"password": "123456789"}, "")
	if short.Code != 400 {
		t.Fatalf("9-character password: status %d, want 400; body %s", short.Code, short.Body)
	}
	var e struct {
		Error string `json:"error"`
		Field string `json:"field"`
	}
	if err := json.Unmarshal(short.Body.Bytes(), &e); err != nil || e.Field != "password" || e.Error == "" {
		t.Errorf("body %s; want an error naming field password (%v)", short.Body, err)
	}
	if len(short.Result().Cookies()) != 0 {
		t.Error("a refused setup must not set a cookie")
	}

	for name, body := range map[string]string{
		"empty body":    "",
		"not json":      "password=abcdefghijk",
		"wrong type":    `{"password":12345678901}`,
		"unknown field": `{"password":"` + goodPassword + `","admin":true}`,
		"trailing data": `{"password":"` + goodPassword + `"} {}`,
		"null":          `null`,
	} {
		rec := f.do("POST", "/api/setup", body, "")
		if rec.Code != 400 {
			t.Errorf("%s: status %d, want 400; body %s", name, rec.Code, rec.Body)
		}
	}
	// None of that created an admin.
	wantJSON(t, f.do("GET", "/api/me", nil, ""), 200, `{"setupDone":false,"authenticated":false}`)

	big := `{"password":"` + strings.Repeat("a", 64<<10) + `"}`
	if rec := f.do("POST", "/api/setup", big, ""); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status %d, want 413", rec.Code)
	}
}

func TestLogin(t *testing.T) {
	f := newFixture(t)
	f.setup()

	rec := f.login("wrong password!")
	wantJSON(t, rec, 401, `{"error":"incorrect password","field":"password"}`)
	if len(rec.Result().Cookies()) != 0 {
		t.Error("a failed login must not set a cookie")
	}

	rec = f.login(goodPassword)
	wantJSON(t, rec, 200, `{"setupDone":true,"authenticated":true}`)
	tok := sessionCookie(t, rec).Value
	if strings.Contains(rec.Body.String(), tok) {
		t.Error("the token must travel only in the cookie, not the body")
	}
	wantJSON(t, f.do("GET", "/api/me", nil, tok), 200, `{"setupDone":true,"authenticated":true}`)
}

func TestLoginBeforeSetupIsUnauthorized(t *testing.T) {
	f := newFixture(t)
	if rec := f.login(goodPassword); rec.Code != 401 {
		t.Errorf("status %d, want 401", rec.Code)
	}
}

func TestSixthBadLoginInAMinuteIs429(t *testing.T) {
	f := newFixture(t)
	f.setup()

	for i := 1; i <= 5; i++ {
		if rec := f.login("wrong password!"); rec.Code != 401 {
			t.Fatalf("bad login %d: status %d, want 401", i, rec.Code)
		}
		f.clk.Advance(time.Second)
	}
	rec := f.login("wrong password!")
	wantJSON(t, rec, 429, `{"error":"too many sign-in attempts; try again in a minute"}`)
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After = %q, want 60", got)
	}
	if rec := f.login(goodPassword); rec.Code != 429 {
		t.Errorf("correct password while limited: status %d, want 429", rec.Code)
	}

	f.clk.Advance(time.Minute)
	if rec := f.login(goodPassword); rec.Code != 200 {
		t.Errorf("after a minute: status %d, want 200; body %s", rec.Code, rec.Body)
	}
}

func TestProtectedRouteNeedsTheCookie(t *testing.T) {
	f := newFixture(t)
	f.srv.protect("GET /api/_probe", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"secret": "data"})
	})
	tok := f.setup()

	wantJSON(t, f.do("GET", "/api/_probe", nil, ""), 401, `{"error":"sign in required"}`)
	wantJSON(t, f.do("GET", "/api/_probe", nil, "forged-token"), 401, `{"error":"sign in required"}`)
	wantJSON(t, f.do("GET", "/api/_probe", nil, tok), 200, `{"secret":"data"}`)

	// The probe is not reachable through a cookie of the wrong name.
	rec := f.doReq("GET", "/api/_probe", nil, "", func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "session", Value: tok})
	})
	if rec.Code != 401 {
		t.Errorf("wrong cookie name: status %d, want 401", rec.Code)
	}

	// Sessions end after 30 days.
	f.clk.Advance(auth.SessionTTL)
	wantJSON(t, f.do("GET", "/api/_probe", nil, tok), 401, `{"error":"sign in required"}`)
}

func TestEverythingElseUnderAPIIsProtected(t *testing.T) {
	f := newFixture(t)
	tok := f.setup()

	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/nope"},
		{"POST", "/api/connections"},
		{"DELETE", "/api/connections/1"},
		{"GET", "/api/"},
		{"GET", "/api/health/extra"},
		{"GET", "/api/logout"},  // wrong method for a known path
		{"GET", "/api/login"},   // wrong method on an open path
		{"PUT", "/api/setup"},   // ditto
		{"POST", "/api/me"},     // ditto
		{"POST", "/api/health"}, // ditto
	} {
		name := tc.method + " " + tc.path
		wantJSON(t, f.do(tc.method, tc.path, nil, ""), 401, `{"error":"sign in required"}`)
		// Signed in, the same requests get a JSON 404, never plain text or HTML.
		rec := f.do(tc.method, tc.path, nil, tok)
		if rec.Code != 404 {
			t.Errorf("%s signed in: status %d, want 404", name, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s signed in: Content-Type %q, want application/json", name, ct)
		}
	}
	// A GET of the logout path must not have signed anyone out.
	wantJSON(t, f.do("GET", "/api/me", nil, tok), 200, `{"setupDone":true,"authenticated":true}`)
}

func TestLogoutEndsTheSession(t *testing.T) {
	f := newFixture(t)
	tok := f.setup()
	other := sessionCookie(t, f.login(goodPassword)).Value

	wantJSON(t, f.do("POST", "/api/logout", nil, ""), 401, `{"error":"sign in required"}`)

	rec := f.do("POST", "/api/logout", nil, tok)
	wantJSON(t, rec, 200, `{"ok":true}`)
	c := sessionCookie(t, rec)
	if c.Value != "" || c.MaxAge >= 0 || c.Path != "/" || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Errorf("logout cookie %+v should expire the session cookie with the same flags", c)
	}

	if rec := f.do("POST", "/api/logout", nil, tok); rec.Code != 401 {
		t.Errorf("reusing the logged-out token: status %d, want 401", rec.Code)
	}
	wantJSON(t, f.do("GET", "/api/me", nil, other), 200, `{"setupDone":true,"authenticated":true}`)
}

func TestSessionCookieFlags(t *testing.T) {
	f := newFixture(t)
	check := func(name string, rec *httptest.ResponseRecorder, secure bool) {
		t.Helper()
		c := sessionCookie(t, rec)
		if !c.HttpOnly {
			t.Errorf("%s: cookie is not HttpOnly", name)
		}
		if c.SameSite != http.SameSiteStrictMode {
			t.Errorf("%s: SameSite = %v, want Strict", name, c.SameSite)
		}
		if c.Path != "/" {
			t.Errorf("%s: Path = %q, want /", name, c.Path)
		}
		if c.Secure != secure {
			t.Errorf("%s: Secure = %v, want %v", name, c.Secure, secure)
		}
		if c.MaxAge != int(auth.SessionTTL/time.Second) {
			t.Errorf("%s: MaxAge = %d, want 30 days", name, c.MaxAge)
		}
		if len(c.Value) < 43 {
			t.Errorf("%s: token %q is shorter than 32 bytes of base64", name, c.Value)
		}
		if c.Domain != "" {
			t.Errorf("%s: Domain = %q; a host-only cookie is wanted", name, c.Domain)
		}
	}

	check("setup", f.do("POST", "/api/setup", map[string]string{"password": goodPassword}, ""), false)
	check("login", f.login(goodPassword), false)

	// Behind TLS (directly or at a proxy) the cookie also gets Secure.
	tlsRec := f.doReq("POST", "/api/login", map[string]string{"password": goodPassword}, "", func(r *http.Request) {
		r.TLS = &tls.ConnectionState{}
	})
	check("login over TLS", tlsRec, true)
	proxied := f.doReq("POST", "/api/login", map[string]string{"password": goodPassword}, "", func(r *http.Request) {
		r.Header.Set("X-Forwarded-Proto", "https")
	})
	check("login behind an https proxy", proxied, true)
}

func TestResponsesAreNotCached(t *testing.T) {
	f := newFixture(t)
	for _, rec := range []*httptest.ResponseRecorder{
		f.do("GET", "/api/health", nil, ""),
		f.do("GET", "/api/me", nil, ""),
		f.do("GET", "/api/nope", nil, ""),
	} {
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
		}
	}
}

func TestNewReturnsTheSameRouter(t *testing.T) {
	f := newFixture(t)
	h := New(f.srv.deps)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/health", nil))
	wantJSON(t, rec, 200, `{"ok":true}`)
}

func TestWriteHelpers(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, 400, "bad thing", "name")
	wantJSON(t, rec, 400, `{"error":"bad thing","field":"name"}`)

	rec = httptest.NewRecorder()
	writeError(rec, 404, "missing", "")
	if strings.Contains(rec.Body.String(), "field") {
		t.Errorf("an empty field must be omitted: %s", rec.Body)
	}

	// Lists are [] and never null, even for nil slices.
	rec = httptest.NewRecorder()
	var none []string
	writeList(rec, http.StatusOK, none)
	wantJSON(t, rec, 200, `[]`)
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Errorf("body %q, want []", rec.Body)
	}
}

func TestWriteStoreError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status int
		field  string
	}{
		{"invalid with field", &store.InvalidError{Field: "iface", Reason: "bad"}, 400, "iface"},
		{"conflict", store.ErrConflict, 409, ""},
		{"not found", store.ErrNotFound, 404, ""},
	} {
		rec := httptest.NewRecorder()
		writeStoreError(rec, tc.err)
		if rec.Code != tc.status {
			t.Errorf("%s: status %d, want %d", tc.name, rec.Code, tc.status)
		}
		var e struct{ Error, Field string }
		if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || e.Field != tc.field || e.Error == "" {
			t.Errorf("%s: body %s", tc.name, rec.Body)
		}
	}

	// Unknown errors are 500 with a generic message: internals never reach the
	// client, but they are logged for the owner.
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	rec := httptest.NewRecorder()
	writeStoreError(rec, errSecretish{})
	wantJSON(t, rec, 500, `{"error":"internal error"}`)
	if !strings.Contains(logged.String(), "permission denied") {
		t.Errorf("the internal error should be logged, got %q", logged.String())
	}
}

type errSecretish struct{}

func (errSecretish) Error() string { return "open /data/key: permission denied" }

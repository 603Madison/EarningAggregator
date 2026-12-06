package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/603madison/earningaggregator/internal/secrets"
	"github.com/603madison/earningaggregator/internal/store"
)

const goodPassword = "correct horse battery"

// testParams hash in about a millisecond instead of the production ~130 ms.
var testParams = argonParams{memoryKiB: 1024, iterations: 1, threads: 1}

// clock is a settable time source, so no test sleeps.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)} }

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

func newService(t *testing.T) (*Service, *store.Store, *clock) {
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
	clk := newClock()
	svc := NewService(st, clk.Now)
	svc.params = testParams // cheap hashing keeps the suite fast; defaults are covered by TestHashAndVerify
	return svc, st, clk
}

func mustSetup(t *testing.T, s *Service) string {
	t.Helper()
	tok, err := s.Setup(context.Background(), goodPassword)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return tok
}

func TestSetupOnceAndHasAdmin(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()

	if has, err := s.HasAdmin(ctx); err != nil || has {
		t.Fatalf("HasAdmin before setup = %v, %v; want false, nil", has, err)
	}
	tok := mustSetup(t, s)
	if !s.Validate(tok) {
		t.Fatal("the token returned by Setup should be valid")
	}
	if has, err := s.HasAdmin(ctx); err != nil || !has {
		t.Fatalf("HasAdmin after setup = %v, %v; want true, nil", has, err)
	}

	if _, err := s.Setup(ctx, "another long password"); !errors.Is(err, ErrAlreadySetup) {
		t.Fatalf("second Setup err = %v; want ErrAlreadySetup", err)
	}
	// The failed second setup must not have replaced the first password.
	if _, err := s.Login(ctx, goodPassword); err != nil {
		t.Fatalf("Login with the original password after a refused second setup: %v", err)
	}

	stored, ok, err := st.GetSetting(ctx, "admin.hash")
	if err != nil || !ok {
		t.Fatalf("admin.hash setting = %q, %v, %v", stored, ok, err)
	}
	if !strings.HasPrefix(stored, "$argon2id$v=19$") {
		t.Errorf("stored hash %q is not an argon2id PHC string", stored)
	}
	if strings.Contains(stored, goodPassword) {
		t.Error("the stored hash contains the password")
	}
}

func TestSetupPasswordLength(t *testing.T) {
	cases := []struct {
		name     string
		password string
		ok       bool
	}{
		{"nine characters", "123456789", false},
		{"empty", "", false},
		{"ten characters", "1234567890", true},
		// Characters, not bytes: nine multi-byte runes are 18 bytes but still too short.
		{"nine unicode characters", strings.Repeat("é", 9), false},
		{"ten unicode characters", strings.Repeat("é", 10), true},
		{"spaces and quotes", `  a "b" 'c' -d `, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newService(t)
			ctx := context.Background()
			tok, err := s.Setup(ctx, tc.password)
			if tc.ok {
				if err != nil {
					t.Fatalf("Setup: %v", err)
				}
				if !s.Validate(tok) {
					t.Error("token should be valid")
				}
				if _, err := s.Login(ctx, tc.password); err != nil {
					t.Errorf("Login with the same password: %v", err)
				}
				return
			}
			var inv *store.InvalidError
			if !errors.Is(err, store.ErrInvalid) || !errors.As(err, &inv) || inv.Field != "password" {
				t.Fatalf("Setup err = %v; want an ErrInvalid on field password", err)
			}
			if tok != "" {
				t.Errorf("token = %q on failure", tok)
			}
			if has, _ := s.HasAdmin(ctx); has {
				t.Error("a refused setup must leave no admin behind")
			}
		})
	}
}

func TestSetupConcurrentOnlyOneWins(t *testing.T) {
	s, _, _ := newService(t)
	var wins, already atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Setup(context.Background(), goodPassword)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrAlreadySetup):
				already.Add(1)
			default:
				t.Errorf("unexpected Setup error: %v", err)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || already.Load() != 5 {
		t.Fatalf("wins=%d already=%d; want 1 and 5", wins.Load(), already.Load())
	}
}

func TestLogin(t *testing.T) {
	s, _, _ := newService(t)
	ctx := context.Background()
	setupTok := mustSetup(t, s)

	if _, err := s.Login(ctx, "wrong password!"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("wrong password err = %v; want ErrBadCredentials", err)
	}
	if _, err := s.Login(ctx, ""); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("empty password err = %v; want ErrBadCredentials", err)
	}
	tok, err := s.Login(ctx, goodPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if tok == setupTok {
		t.Error("each login must mint a new token")
	}
	if !s.Validate(tok) || !s.Validate(setupTok) {
		t.Error("both tokens should be valid at once")
	}
}

func TestLoginBeforeSetupIsBadCredentials(t *testing.T) {
	s, _, _ := newService(t)
	if _, err := s.Login(context.Background(), goodPassword); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("err = %v; want ErrBadCredentials", err)
	}
}

func TestLoginRateLimit(t *testing.T) {
	s, _, clk := newService(t)
	ctx := context.Background()
	mustSetup(t, s)

	for i := 1; i <= 5; i++ {
		if _, err := s.Login(ctx, "wrong password!"); !errors.Is(err, ErrBadCredentials) {
			t.Fatalf("failure %d err = %v; want ErrBadCredentials", i, err)
		}
		clk.Advance(5 * time.Second)
	}
	// Five failures inside a minute: the sixth attempt is refused, even with
	// the right password, so guessing cannot continue.
	if _, err := s.Login(ctx, "wrong password!"); !errors.Is(err, ErrTooMany) {
		t.Fatalf("sixth attempt err = %v; want ErrTooMany", err)
	}
	if _, err := s.Login(ctx, goodPassword); !errors.Is(err, ErrTooMany) {
		t.Fatalf("correct password while limited err = %v; want ErrTooMany", err)
	}

	// Failures happened at +0, +5, +10, +15 and +20 s and the clock is at +25 s.
	// Refused attempts are not failures, so the limit lifts as the oldest
	// failures age out of the minute.
	clk.Advance(31 * time.Second) // +56 s: all five failures are still inside
	if _, err := s.Login(ctx, goodPassword); !errors.Is(err, ErrTooMany) {
		t.Fatalf("still inside the window err = %v; want ErrTooMany", err)
	}
	clk.Advance(10 * time.Second) // +66 s: the +0 and +5 s failures aged out, three remain
	if _, err := s.Login(ctx, goodPassword); err != nil {
		t.Fatalf("Login after the window: %v", err)
	}
}

func TestLoginRateLimitWindowEdge(t *testing.T) {
	s, _, clk := newService(t)
	ctx := context.Background()
	mustSetup(t, s)
	for i := 0; i < 5; i++ {
		s.Login(ctx, "wrong password!")
	}
	clk.Advance(59*time.Second + 999*time.Millisecond)
	if _, err := s.Login(ctx, goodPassword); !errors.Is(err, ErrTooMany) {
		t.Fatalf("just inside the minute err = %v; want ErrTooMany", err)
	}
	clk.Advance(time.Millisecond)
	if _, err := s.Login(ctx, goodPassword); err != nil {
		t.Fatalf("a full minute later: %v", err)
	}
}

func TestSuccessfulLoginClearsFailures(t *testing.T) {
	s, _, _ := newService(t)
	ctx := context.Background()
	mustSetup(t, s)
	for round := 0; round < 3; round++ {
		for i := 0; i < 4; i++ {
			if _, err := s.Login(ctx, "wrong password!"); !errors.Is(err, ErrBadCredentials) {
				t.Fatalf("round %d failure %d err = %v", round, i, err)
			}
		}
		if _, err := s.Login(ctx, goodPassword); err != nil {
			t.Fatalf("round %d: correct login: %v", round, err)
		}
	}
}

func TestSessionExpiryAndLogout(t *testing.T) {
	s, _, clk := newService(t)
	ctx := context.Background()
	tok := mustSetup(t, s)

	clk.Advance(SessionTTL - time.Second)
	if !s.Validate(tok) {
		t.Fatal("token should be valid one second before 30 days")
	}
	clk.Advance(time.Second)
	if s.Validate(tok) {
		t.Fatal("token should expire at 30 days")
	}
	if SessionTTL != 30*24*time.Hour {
		t.Errorf("SessionTTL = %v; want 30 days", SessionTTL)
	}

	// Logout removes one session and leaves others alone.
	a, err := s.Login(ctx, goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Login(ctx, goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	s.Logout(a)
	if s.Validate(a) {
		t.Error("a logged-out token must not validate")
	}
	if !s.Validate(b) {
		t.Error("logging one session out must not end another")
	}
	s.Logout(a) // second logout, unknown and empty tokens: no panic
	s.Logout("")
	s.Logout("not a token")
}

func TestValidateRejectsJunk(t *testing.T) {
	s, _, _ := newService(t)
	mustSetup(t, s)
	for _, tok := range []string{"", " ", "abc", strings.Repeat("A", 43), "\x00"} {
		if s.Validate(tok) {
			t.Errorf("Validate(%q) = true", tok)
		}
	}
}

func TestTokensAreRandomAndLong(t *testing.T) {
	s, _, _ := newService(t)
	seen := map[string]bool{}
	first := mustSetup(t, s)
	seen[first] = true
	for i := 0; i < 5; i++ {
		tok, err := s.Login(context.Background(), goodPassword)
		if err != nil {
			t.Fatal(err)
		}
		if seen[tok] {
			t.Fatalf("token %q repeated", tok)
		}
		seen[tok] = true
	}
	for tok := range seen {
		// 32 random bytes in unpadded base64 are 43 characters.
		if len(tok) < 43 || strings.ContainsAny(tok, "=+/ ") {
			t.Errorf("token %q is too short or not URL-safe base64", tok)
		}
	}
}

func TestExpiredSessionsArePruned(t *testing.T) {
	s, _, clk := newService(t)
	mustSetup(t, s)
	clk.Advance(SessionTTL + time.Hour)
	if _, err := s.Login(context.Background(), goodPassword); err != nil {
		t.Fatal(err)
	}
	s.sessMu.Lock()
	n := len(s.sessions)
	s.sessMu.Unlock()
	if n != 1 {
		t.Errorf("%d sessions held after the old one expired; want 1", n)
	}
}

func TestHashAndVerify(t *testing.T) {
	enc, err := hashPassword("some long password", defaultParams)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Errorf("encoded hash %q has unexpected parameters", enc)
	}
	enc2, _ := hashPassword("some long password", defaultParams)
	if enc == enc2 {
		t.Error("two hashes of one password must differ (random salt)")
	}
	for pw, want := range map[string]bool{"some long password": true, "some long passwore": false, "": false} {
		got, err := verifyPassword(enc, pw)
		if err != nil || got != want {
			t.Errorf("verifyPassword(%q) = %v, %v; want %v, nil", pw, got, err, want)
		}
	}
}

func TestVerifyRejectsMalformedHashes(t *testing.T) {
	good, err := hashPassword("some long password", defaultParams)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(good, "$") // "", argon2id, v=19, params, salt, hash
	with := func(i int, v string) string {
		p := append([]string(nil), parts...)
		p[i] = v
		return strings.Join(p, "$")
	}
	bad := map[string]string{
		"empty":            "",
		"plain text":       "hunter2",
		"wrong algorithm":  with(1, "argon2i"),
		"wrong version":    with(2, "v=16"),
		"huge memory":      with(3, "m=4194304,t=3,p=2"),
		"huge time":        with(3, "m=65536,t=1000,p=2"),
		"zero parallelism": with(3, "m=65536,t=3,p=0"),
		"garbage params":   with(3, "m=x,t=y,p=z"),
		"trailing params":  with(3, "m=65536,t=3,p=2,q=1"),
		"bad salt":         with(4, "!!!"),
		"short salt":       with(4, "AAAA"),
		"bad hash":         with(5, "!!!"),
		"short hash":       with(5, "AAAA"),
		"missing field":    strings.Join(parts[:5], "$"),
	}
	for name, enc := range bad {
		t.Run(name, func(t *testing.T) {
			ok, err := verifyPassword(enc, "some long password")
			if ok || err == nil {
				t.Errorf("verifyPassword = %v, %v; want false and an error", ok, err)
			}
		})
	}
}

func TestLoginWithCorruptStoredHashIsAnErrorNotACredentialFailure(t *testing.T) {
	s, st, _ := newService(t)
	ctx := context.Background()
	if err := st.SetSetting(ctx, "admin.hash", "garbage"); err != nil {
		t.Fatal(err)
	}
	_, err := s.Login(ctx, goodPassword)
	if err == nil || errors.Is(err, ErrBadCredentials) || errors.Is(err, ErrTooMany) {
		t.Fatalf("err = %v; want an internal error, not a credential failure", err)
	}
	if has, _ := s.HasAdmin(ctx); !has {
		t.Error("a stored hash, even a corrupt one, means setup is done")
	}
}

// Package auth holds the single admin password (argon2id, kept in the store's
// settings) and the in-memory sessions that sign the owner in.
//
// The API never sees a hash. It calls Setup or Login with a password and gets
// back a random session token, then asks Validate whether a token is live.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"github.com/603madison/earningaggregator/internal/store"
)

const (
	// SessionTTL is how long a session stays valid after it is created.
	SessionTTL = 30 * 24 * time.Hour

	// MinPasswordLength is counted in characters (runes), not bytes.
	MinPasswordLength = 10

	// A fifth failure inside failureWindow locks sign-in until the oldest of
	// them is a full window old.
	maxFailures   = 5
	failureWindow = time.Minute

	// keyHash is the setting that holds the encoded admin password hash.
	keyHash = "admin.hash"

	tokenBytes = 32
	saltBytes  = 16
	hashBytes  = 32
)

var (
	// ErrAlreadySetup means Setup was called after an admin password exists.
	ErrAlreadySetup = errors.New("auth: admin password already set")
	// ErrBadCredentials means the password was wrong (or no admin exists yet).
	ErrBadCredentials = errors.New("auth: incorrect password")
	// ErrTooMany means sign-in is locked after too many recent failures.
	ErrTooMany = errors.New("auth: too many failed sign-in attempts")
)

// Service keeps the admin password check and the live sessions. It is safe for
// concurrent use.
type Service struct {
	st     *store.Store
	now    func() time.Time
	params argonParams

	// authMu serializes Setup and Login. That makes "check, then record the
	// failure" atomic, so a burst of parallel guesses cannot slip past the
	// limit, and it means at most one 64 MiB hash runs at a time on a small
	// machine. Validate does not take it, so a slow sign-in never blocks
	// requests that are already signed in.
	authMu sync.Mutex
	fails  []time.Time // recent failed logins, oldest first; guarded by authMu

	sessMu   sync.Mutex
	sessions map[[sha256.Size]byte]time.Time // sha256(token) -> expiry; guarded by sessMu
}

// NewService returns a Service on st. now is the clock for session expiry and
// the sign-in rate limit; tests pass a fake.
func NewService(st *store.Store, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{
		st:       st,
		now:      now,
		params:   defaultParams,
		sessions: make(map[[sha256.Size]byte]time.Time),
	}
}

// HasAdmin reports whether the admin password has been set.
func (s *Service) HasAdmin(ctx context.Context) (bool, error) {
	_, ok, err := s.st.GetSetting(ctx, keyHash)
	if err != nil {
		return false, fmt.Errorf("auth: %w", err)
	}
	return ok, nil
}

// Setup sets the admin password and returns a session token. It works only
// while no admin exists (otherwise ErrAlreadySetup), and the password needs at
// least MinPasswordLength characters (otherwise an ErrInvalid error naming the
// field "password").
func (s *Service) Setup(ctx context.Context, password string) (string, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()

	if has, err := s.HasAdmin(ctx); err != nil {
		return "", err
	} else if has {
		return "", ErrAlreadySetup
	}
	if utf8.RuneCountInString(password) < MinPasswordLength {
		return "", &store.InvalidError{
			Field:  "password",
			Reason: fmt.Sprintf("use at least %d characters", MinPasswordLength),
		}
	}
	enc, err := hashPassword(password, s.params)
	if err != nil {
		return "", err
	}
	if err := s.st.SetSetting(ctx, keyHash, enc); err != nil {
		return "", fmt.Errorf("auth: %w", err)
	}
	return s.newSession()
}

// Login checks the password and returns a new session token. After five
// failures in a minute it returns ErrTooMany for every attempt, right password
// or not, until the minute has passed. Before setup there is nothing to check
// against, so it returns ErrBadCredentials.
func (s *Service) Login(ctx context.Context, password string) (string, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()

	now := s.now()
	s.pruneFailures(now)
	if len(s.fails) >= maxFailures {
		return "", ErrTooMany
	}

	enc, ok, err := s.st.GetSetting(ctx, keyHash)
	if err != nil {
		return "", fmt.Errorf("auth: %w", err)
	}
	if !ok {
		return "", ErrBadCredentials
	}
	match, err := verifyPassword(enc, password)
	if err != nil {
		// A damaged stored hash is a server fault, not a wrong password, and
		// must not count against the owner.
		return "", err
	}
	if !match {
		s.fails = append(s.fails, now)
		return "", ErrBadCredentials
	}
	s.fails = nil
	return s.newSession()
}

// pruneFailures drops failures a full window or more old. Called with authMu held.
func (s *Service) pruneFailures(now time.Time) {
	cutoff := now.Add(-failureWindow)
	i := 0
	for i < len(s.fails) && !s.fails[i].After(cutoff) {
		i++
	}
	s.fails = s.fails[i:]
}

// Validate reports whether token names a live session.
func (s *Service) Validate(token string) bool {
	if token == "" {
		return false
	}
	key := sha256.Sum256([]byte(token))
	now := s.now()

	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	exp, ok := s.sessions[key]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(s.sessions, key)
		return false
	}
	return true
}

// Logout ends the session. Unknown tokens are ignored.
func (s *Service) Logout(token string) {
	key := sha256.Sum256([]byte(token))
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	delete(s.sessions, key)
}

// newSession mints a random token and remembers only its SHA-256, so lookups
// compare digests rather than the secret itself.
func (s *Service) newSession() (string, error) {
	raw := make([]byte, tokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("auth: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	key := sha256.Sum256([]byte(token))
	now := s.now()

	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	for k, exp := range s.sessions { // keep the map from growing with dead sessions
		if !now.Before(exp) {
			delete(s.sessions, k)
		}
	}
	s.sessions[key] = now.Add(SessionTTL)
	return token, nil
}

// argonParams are the argon2id cost settings. They are written into every
// encoded hash, so they can change later without breaking stored passwords.
type argonParams struct {
	memoryKiB  uint32
	iterations uint32
	threads    uint8
}

// defaultParams use 64 MiB and about 130 ms on a desktop core; a Pi 4 needs a
// few hundred ms. Fine for one owner signing in now and then.
var defaultParams = argonParams{memoryKiB: 64 * 1024, iterations: 3, threads: 2}

// Bounds applied to parameters read back from the database, so a damaged or
// tampered value cannot make a login allocate gigabytes or spin for minutes.
const (
	maxMemoryKiB  = 256 * 1024
	maxIterations = 10
	maxThreads    = 16
	minSaltBytes  = 8
	maxSaltBytes  = 64
	minHashBytes  = 16
	maxHashBytes  = 64
)

// hashPassword returns "$argon2id$v=19$m=..,t=..,p=..$<salt>$<hash>" with a
// fresh random salt (unpadded standard base64, as in the reference format).
func hashPassword(password string, p argonParams) (string, error) {
	salt := make([]byte, saltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: %w", err)
	}
	sum := argon2.IDKey([]byte(password), salt, p.iterations, p.memoryKiB, p.threads, hashBytes)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, p.memoryKiB, p.iterations, p.threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(sum)), nil
}

var errBadHash = errors.New("auth: stored admin hash is not a valid argon2id hash")

// verifyPassword recomputes the hash with the stored salt and parameters and
// compares in constant time. A malformed encoding is an error, never a match.
func verifyPassword(encoded, password string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != fmt.Sprintf("v=%d", argon2.Version) {
		return false, errBadHash
	}
	var p argonParams
	var threads uint
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memoryKiB, &p.iterations, &threads); err != nil ||
		parts[3] != fmt.Sprintf("m=%d,t=%d,p=%d", p.memoryKiB, p.iterations, threads) {
		return false, errBadHash
	}
	if p.memoryKiB < 8 || p.memoryKiB > maxMemoryKiB ||
		p.iterations < 1 || p.iterations > maxIterations ||
		threads < 1 || threads > maxThreads {
		return false, errBadHash
	}
	p.threads = uint8(threads)

	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < minSaltBytes || len(salt) > maxSaltBytes {
		return false, errBadHash
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(want) < minHashBytes || len(want) > maxHashBytes {
		return false, errBadHash
	}

	got := argon2.IDKey([]byte(password), salt, p.iterations, p.memoryKiB, p.threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

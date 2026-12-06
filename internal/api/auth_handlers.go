package api

import (
	"errors"
	"net/http"

	"github.com/603madison/earningaggregator/internal/auth"
)

// sessionCookieName is the cookie that carries the session token.
const sessionCookieName = "ea_session"

type passwordRequest struct {
	Password string `json:"password"`
}

type meResponse struct {
	SetupDone     bool `json:"setupDone"`
	Authenticated bool `json:"authenticated"`
}

// handleMe tells the UI which screen to show: setup, sign-in or the app.
func (s *server) handleMe(w http.ResponseWriter, r *http.Request) {
	has, err := s.deps.Auth.HasAdmin(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, meResponse{SetupDone: has, Authenticated: s.authenticated(r)})
}

// handleSetup sets the admin password, once, and signs the owner in.
func (s *server) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req passwordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	token, err := s.deps.Auth.Setup(r.Context(), req.Password)
	switch {
	case errors.Is(err, auth.ErrAlreadySetup):
		writeError(w, http.StatusConflict, "an admin password is already set", "")
	case err != nil:
		writeStoreError(w, err)
	default:
		s.signedIn(w, r, token)
	}
}

// handleLogin checks the password. After five failures in a minute it answers
// 429 to everyone: the limit is global rather than per client address, because
// there is one admin and a forwarded client address can be spoofed.
func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req passwordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	token, err := s.deps.Auth.Login(r.Context(), req.Password)
	switch {
	case errors.Is(err, auth.ErrBadCredentials):
		writeError(w, http.StatusUnauthorized, "incorrect password", "password")
	case errors.Is(err, auth.ErrTooMany):
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "too many sign-in attempts; try again in a minute", "")
	case err != nil:
		writeStoreError(w, err)
	default:
		s.signedIn(w, r, token)
	}
}

// handleLogout ends this session and clears the cookie.
func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookieName); err == nil {
		s.deps.Auth.Logout(c.Value)
	}
	http.SetCookie(w, s.sessionCookie(r, "", -1))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// signedIn sets the session cookie and answers with the new state. The token
// travels only in the cookie, never in the body.
func (s *server) signedIn(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, s.sessionCookie(r, token, int(auth.SessionTTL.Seconds())))
	writeJSON(w, http.StatusOK, meResponse{SetupDone: true, Authenticated: true})
}

// sessionCookie builds the cookie: HttpOnly so scripts cannot read it,
// SameSite=Strict so other sites cannot ride it, host-only on Path=/. Secure is
// added when the request arrived over TLS, directly or via a proxy that says
// so; over plain HTTP on the LAN a Secure cookie would never be sent back.
// maxAge < 0 expires it.
func (s *server) sessionCookie(r *http.Request, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     sessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteStrictMode,
	}
}

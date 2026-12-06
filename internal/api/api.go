// Package api is the service's HTTP surface: JSON under /api/, session-cookie
// auth, and one place where routes are registered.
//
// Adding a route: open ones (health, setup, login) are registered in New; every
// other route is registered in protectedRoutes with s.protect, which puts the
// session check in front of it. Anything else under /api/ is answered by the
// catch-all, which also needs a session, so a route cannot be exposed by
// forgetting to wrap it.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	"github.com/603madison/earningaggregator/internal/auth"
	"github.com/603madison/earningaggregator/internal/store"
)

// Deps is everything the handlers need. Later tasks add the controller, the
// IP checker and the provider registry here.
type Deps struct {
	Store *store.Store
	Auth  *auth.Service
	Now   func() time.Time
}

// server routes requests and holds the dependencies.
type server struct {
	deps Deps
	mux  *http.ServeMux
}

// New returns the API handler. It serves only /api/ paths.
func New(d Deps) http.Handler { return newServer(d) }

func newServer(d Deps) *server {
	if d.Now == nil {
		d.Now = time.Now
	}
	s := &server{deps: d, mux: http.NewServeMux()}

	// Open routes: no session needed.
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/me", s.handleMe)
	s.mux.HandleFunc("POST /api/setup", s.handleSetup)
	s.mux.HandleFunc("POST /api/login", s.handleLogin)

	// Everything else under /api/ needs a session. The catch-all makes unknown
	// paths and wrong methods answer 401 when signed out and a JSON 404 when
	// signed in, so a signed-out visitor learns nothing about what exists.
	s.protect("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not found", "")
	})
	s.protectedRoutes()
	return s
}

// protectedRoutes is the one list of routes that need a session. Later tasks
// add their routes here, one s.protect line each.
func (s *server) protectedRoutes() {
	s.protect("POST /api/logout", s.handleLogout)
}

// protect registers a route behind the session check.
func (s *server) protect(pattern string, h http.HandlerFunc) {
	s.mux.Handle(pattern, s.requireSession(h))
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// requireSession answers 401 unless the request carries a live session cookie.
func (s *server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authenticated(r) {
			writeError(w, http.StatusUnauthorized, "sign in required", "")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authenticated reports whether r carries a live session cookie.
func (s *server) authenticated(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	return err == nil && s.deps.Auth.Validate(c.Value)
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// maxBodyBytes caps JSON request bodies; the largest legitimate one is a few
// hundred bytes.
const maxBodyBytes = 16 << 10

// decodeJSON reads one JSON object from the request body into v. Unknown
// fields, trailing data and oversized bodies are refused. On failure it has
// already written the error response and returns false.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if err == nil {
		if _, extra := dec.Token(); extra != io.EOF {
			err = errors.New("unexpected data after the JSON object")
		}
	}
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body is too large", "")
	} else {
		writeError(w, http.StatusBadRequest, "request body must be one JSON object with known fields", "")
	}
	return false
}

// errorBody is the shape of every error response.
type errorBody struct {
	Error string `json:"error"`
	Field string `json:"field,omitempty"`
}

// writeJSON writes v as the JSON response. Responses are never cached, since
// they can hold per-session data.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		log.Printf("api: encode response: %v", err)
		status, body = http.StatusInternalServerError, []byte(`{"error":"internal error"}`)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

// writeList writes a JSON array; a nil slice becomes [] rather than null.
func writeList[T any](w http.ResponseWriter, status int, items []T) {
	if items == nil {
		items = []T{}
	}
	writeJSON(w, status, items)
}

// writeError writes {"error": msg} plus "field" when field is not empty.
func writeError(w http.ResponseWriter, status int, msg, field string) {
	writeJSON(w, status, errorBody{Error: msg, Field: field})
}

// writeStoreError maps a store (or auth) error to its status: invalid input
// is 400 and names the field, a conflict is 409, a missing row is 404.
// Anything else is logged and answered with a generic 500, because messages
// from the filesystem or database do not belong in a response.
func writeStoreError(w http.ResponseWriter, err error) {
	var inv *store.InvalidError
	switch {
	case errors.As(err, &inv):
		writeError(w, http.StatusBadRequest, inv.Reason, inv.Field)
	case errors.Is(err, store.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error(), "")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, err.Error(), "")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error(), "")
	default:
		log.Printf("api: internal error: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error", "")
	}
}

package httpapi

import (
	"errors"
	"net"
	"net/http"
	"net/mail"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/ai-code-101/readly-api/internal/account"
	"github.com/ai-code-101/readly-api/internal/store"
)

const (
	minPasswordLen = 8
	maxPasswordLen = 72 // bcrypt's limit, in bytes
	maxLoginFails  = 10 // per email per IP, per window
	loginWindow    = 15 * time.Minute
)

// dummyHash is compared against when an email has no password, so a login
// takes the same time whether or not the account exists.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("readly-timing-equaliser"), bcrypt.DefaultCost)

// loginLimiter counts failed sign-ins per (email, IP) in memory.
type loginLimiter struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

func (l *loginLimiter) blocked(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails == nil {
		l.fails = map[string][]time.Time{}
	}
	cut := time.Now().Add(-loginWindow)
	kept := l.fails[key][:0]
	for _, t := range l.fails[key] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.fails, key)
	} else {
		l.fails[key] = kept
	}
	return len(kept) >= maxLoginFails
}

func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails == nil {
		l.fails = map[string][]time.Time{}
	}
	l.fails[key] = append(l.fails[key], time.Now())
}

func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// normaliseEmail returns the lower-cased address or "" if it isn't valid.
func normaliseEmail(s string) string {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || !strings.Contains(s[strings.LastIndex(s, "@")+1:], ".") {
		return ""
	}
	return strings.ToLower(s)
}

func checkPassword(p string) string {
	switch {
	case utf8.RuneCountInString(p) < minPasswordLen:
		return "use at least 8 characters for your password"
	case len(p) > maxPasswordLen:
		return "that password is too long (max 72 characters)"
	}
	return ""
}

// startSession signs the user in on this browser and answers with /me.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *store.User, status int) {
	token, hash, err := account.NewSessionToken()
	if err == nil {
		err = s.store.CreateSession(r.Context(), u.ID, hash, sessionTTL)
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: s.cookieSecure,
		SameSite: http.SameSiteLaxMode, MaxAge: int(sessionTTL.Seconds()),
	})
	resp, err := s.meFor(r.Context(), u)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, status, resp)
}

// signUp creates an email + password account. The username is chosen here,
// so the reader has a community profile straight away.
func (s *Server) signUp(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email       string `json:"email"`
		Password    string `json:"password"`
		Username    string `json:"username"`
		DisplayName string `json:"displayName"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	email := normaliseEmail(in.Email)
	if email == "" {
		writeError(w, http.StatusBadRequest, "enter a valid email address")
		return
	}
	if msg := checkUsername(&in.Username); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := checkPassword(in.Password); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	name := strings.Join(strings.Fields(in.DisplayName), " ")
	if utf8.RuneCountInString(name) > 50 {
		writeError(w, http.StatusBadRequest, "display name is too long (max 50 characters)")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	u, err := s.store.CreatePasswordUser(r.Context(), email, string(hash), in.Username, name)
	switch {
	case errors.Is(err, store.ErrEmailTaken):
		writeCodedError(w, http.StatusConflict, "email_taken", "an account with this email already exists — sign in instead")
		return
	case errors.Is(err, store.ErrConflict):
		writeCodedError(w, http.StatusConflict, "username_taken", "that username is taken")
		return
	case err != nil:
		s.storeError(w, r, err)
		return
	}
	s.startSession(w, r, u, http.StatusCreated)
}

// signIn checks an email + password.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	key := email + "|" + clientIP(r)
	if s.logins.blocked(key) {
		w.Header().Set("Retry-After", "900")
		writeError(w, http.StatusTooManyRequests, "too many attempts — please wait 15 minutes and try again")
		return
	}
	u, hash, err := s.store.PasswordLogin(r.Context(), email)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.storeError(w, r, err)
		return
	}
	check := []byte(hash)
	if hash == "" {
		check = dummyHash
	}
	if bcrypt.CompareHashAndPassword(check, []byte(in.Password)) != nil || hash == "" {
		s.logins.fail(key)
		if u != nil && hash == "" && u.GoogleLinked {
			writeCodedError(w, http.StatusUnauthorized, "use_google", "this account signs in with Google — use Continue with Google")
			return
		}
		writeCodedError(w, http.StatusUnauthorized, "bad_credentials", "wrong email or password")
		return
	}
	s.logins.reset(key)
	s.startSession(w, r, u, http.StatusOK)
}

// changePassword sets a password (Google accounts may add one) or changes it.
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	var in struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if u.Email == nil {
		writeError(w, http.StatusBadRequest, "add an email address to your account first")
		return
	}
	cur, err := s.store.PasswordHash(r.Context(), u.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if cur != "" && bcrypt.CompareHashAndPassword([]byte(cur), []byte(in.Current)) != nil {
		writeError(w, http.StatusBadRequest, "your current password is wrong")
		return
	}
	if msg := checkPassword(in.New); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.New), bcrypt.DefaultCost)
	if err == nil {
		err = s.store.SetPassword(r.Context(), u.ID, string(hash))
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"google.golang.org/api/idtoken"

	"github.com/ai-code-101/readly-api/internal/account"
	"github.com/ai-code-101/readly-api/internal/imaging"
	"github.com/ai-code-101/readly-api/internal/store"
)

// userView is the signed-in reader's own account (never shown to others).
type userView struct {
	store.User
	AvatarURL    string `json:"avatarUrl"`
	HasProfile   bool   `json:"hasProfile"`
	IsSubscriber bool   `json:"-"`
}

func avatarURL(userID, version string) string {
	if version == "" {
		return ""
	}
	return "/api/v1/avatars/" + userID + "?v=" + url.QueryEscape(version)
}

func viewUser(u *store.User) userView {
	return userView{User: *u, AvatarURL: avatarURL(u.ID, u.AvatarVersion), HasProfile: u.Username != nil}
}

// authorView is how other readers see someone in the community.
type authorView struct {
	Username    string `json:"username"`
	DisplayName string `json:"displayName"`
	AvatarURL   string `json:"avatarUrl"`
}

func viewAuthor(a store.Author) authorView {
	return authorView{Username: a.Username, DisplayName: a.DisplayName, AvatarURL: avatarURL(a.ID, a.AvatarVersion)}
}

// ---- Google sign-in -------------------------------------------------------------

func googleIDTokenVerifier(clientID string) GoogleVerifier {
	return func(ctx context.Context, token string) (*store.GoogleIdentity, error) {
		p, err := idtoken.Validate(ctx, token, clientID)
		if err != nil {
			return nil, err
		}
		email, _ := p.Claims["email"].(string)
		if verified, _ := p.Claims["email_verified"].(bool); !verified {
			email = ""
		}
		name, _ := p.Claims["name"].(string)
		return &store.GoogleIdentity{Subject: p.Subject, Email: email, Name: name}, nil
	}
}

func (s *Server) authConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"googleClientId": s.googleClientID})
}

// googleSignIn exchanges a Google ID token (from "Sign in with Google" in the
// browser) for a Readly session. If the browser already has a session (for
// example a subscriber known by phone number), the Google account is linked to it.
func (s *Server) googleSignIn(w http.ResponseWriter, r *http.Request) {
	if s.verifyGoogle == nil {
		writeError(w, http.StatusServiceUnavailable, "Google sign-in is not configured")
		return
	}
	var in struct {
		Credential string `json:"credential"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	g, err := s.verifyGoogle(r.Context(), in.Credential)
	if err != nil || g.Subject == "" {
		writeError(w, http.StatusUnauthorized, "Google sign-in failed, please try again")
		return
	}
	linkTo := ""
	if token := sessionToken(r); token != "" {
		if cur, err := s.store.UserBySession(r.Context(), account.HashToken(token)); err == nil {
			linkTo = cur.ID
		}
	}
	u, err := s.store.SignInWithGoogle(r.Context(), *g, linkTo)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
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
	writeJSON(w, http.StatusOK, resp)
}

// ---- profiles -------------------------------------------------------------------

var usernameRE = regexp.MustCompile(`^[a-z0-9_]{3,20}$`)

var reservedUsernames = map[string]bool{
	"admin": true, "administrator": true, "readly": true, "support": true, "help": true, "moderator": true,
	"mod": true, "staff": true, "official": true, "root": true, "system": true, "api": true, "me": true,
	"settings": true, "community": true, "profile": true, "null": true, "undefined": true, "team": true,
}

// checkUsername normalises name to lower case and returns why it can't be used, or "".
func checkUsername(name *string) string {
	*name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(*name), "@"))
	switch {
	case !usernameRE.MatchString(*name):
		return "usernames are 3–20 characters: letters, numbers and _"
	case reservedUsernames[*name]:
		return "that username is reserved"
	}
	return ""
}

func (s *Server) usernameAvailable(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if msg := checkUsername(&name); msg != "" {
		writeJSON(w, http.StatusOK, map[string]any{"username": name, "available": false, "reason": msg})
		return
	}
	except := ""
	if token := sessionToken(r); token != "" {
		if u, err := s.store.UserBySession(r.Context(), account.HashToken(token)); err == nil {
			except = u.ID
		}
	}
	taken, err := s.store.UsernameTaken(r.Context(), name, except)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	resp := map[string]any{"username": name, "available": !taken}
	if taken {
		resp["reason"] = "that username is taken"
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) updateProfile(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	var in store.ProfileUpdate
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Username != nil {
		if msg := checkUsername(in.Username); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	} else if u.Username == nil {
		writeError(w, http.StatusBadRequest, "choose a username")
		return
	}
	if in.DisplayName != nil {
		*in.DisplayName = strings.Join(strings.Fields(*in.DisplayName), " ")
		if utf8.RuneCountInString(*in.DisplayName) > 50 {
			writeError(w, http.StatusBadRequest, "display name is too long (max 50 characters)")
			return
		}
	}
	if in.Bio != nil {
		*in.Bio = strings.TrimSpace(*in.Bio)
		if utf8.RuneCountInString(*in.Bio) > 200 {
			writeError(w, http.StatusBadRequest, "bio is too long (max 200 characters)")
			return
		}
	}
	nu, err := s.store.UpdateProfile(r.Context(), u.ID, in)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "that username is taken")
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	resp, err := s.meFor(r.Context(), nu)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// uploadAvatar takes a multipart "image" field, crops it to a 256px square and stores it.
func (s *Server) uploadAvatar(w http.ResponseWriter, r *http.Request) {
	if s.uploadsDisabled(w) {
		return
	}
	u := currentUser(r)
	if !s.parseMultipart(w, r, s.maxImageBytes) {
		return
	}
	data, present, err := formFile(r, "image", s.maxImageBytes)
	if err != nil || !present {
		writeError(w, http.StatusBadRequest, errMsg(err, "choose a picture"))
		return
	}
	if _, err := imaging.Sniff(data); err != nil {
		writeError(w, http.StatusBadRequest, "use a JPEG, PNG, WebP or GIF picture")
		return
	}
	sq, err := imaging.Square(data, 256)
	if err != nil {
		writeError(w, http.StatusBadRequest, "that picture could not be read")
		return
	}
	version := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	key := "avatars/" + u.ID + "/" + version + ".jpg"
	if err := s.blob.Put(r.Context(), key, "image/jpeg", bytes.NewReader(sq)); err != nil {
		s.log.Error("store avatar", "err", err)
		writeError(w, http.StatusInternalServerError, "could not save the picture")
		return
	}
	old, err := s.store.SetAvatar(r.Context(), u.ID, &key, &version)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.deleteBlob(old)
	s.me(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s.reloadUser(r, u))))
}

func (s *Server) deleteAvatar(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	old, err := s.store.SetAvatar(r.Context(), u.ID, nil, nil)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.deleteBlob(old)
	s.me(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s.reloadUser(r, u))))
}

func (s *Server) reloadUser(r *http.Request, u *store.User) *store.User {
	if nu, err := s.store.GetUser(r.Context(), u.ID); err == nil {
		return nu
	}
	return u
}

func (s *Server) deleteBlob(key *string) {
	if key == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.blob.Delete(ctx, *key); err != nil {
		s.log.Warn("delete file", "key", *key, "err", err)
	}
}

func (s *Server) serveAvatar(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !validUUID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	u, err := s.store.GetUser(r.Context(), id)
	if err != nil || u.AvatarKey == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	cache := "public, max-age=300"
	if r.URL.Query().Get("v") == u.AvatarVersion {
		cache = "public, max-age=31536000, immutable"
	}
	s.blob.Serve(w, r, *u.AvatarKey, "image/jpeg", cache)
}

// publicProfile is what anyone can see about a reader with a profile.
func (s *Server) publicProfile(w http.ResponseWriter, r *http.Request) {
	u, err := s.store.UserByUsername(r.Context(), chi.URLParam(r, "username"))
	if err != nil || u.Username == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"username":    *u.Username,
		"displayName": u.DisplayName,
		"bio":         u.Bio,
		"avatarUrl":   avatarURL(u.ID, u.AvatarVersion),
		"joinedAt":    u.CreatedAt,
	})
}

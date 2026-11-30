// Package httpapi exposes the REST API consumed by the reader and admin apps.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/ai-code-101/readly-api/internal/blob"
	"github.com/ai-code-101/readly-api/internal/store"
)

type Server struct {
	store          *store.Store
	adminToken     string
	allowedOrigins map[string]bool
	maxEPUBBytes   int64
	maxImageBytes  int64
	log            *slog.Logger

	subHours     int
	subPriceKES  int
	cookieSecure bool

	blob           blob.Store
	blobEphemeral  bool
	maxAudioBytes  int64
	publicURL      string
	googleClientID string
	verifyGoogle   GoogleVerifier
	logins         loginLimiter
}

// GoogleVerifier checks a Google ID token and returns who it belongs to.
type GoogleVerifier func(ctx context.Context, idToken string) (*store.GoogleIdentity, error)

type Options struct {
	AdminToken     string
	AllowedOrigins []string
	MaxEPUBBytes   int64
	MaxImageBytes  int64
	Logger         *slog.Logger

	SubscriptionHours    int
	SubscriptionPriceKES int
	CookieSecure         bool

	// Blob holds audiobook chapters and profile pictures. Defaults to a
	// temporary local directory.
	Blob          blob.Store
	MaxAudioBytes int64
	// BlobEphemeral refuses new uploads because Blob would not survive a
	// restart (local disk on Cloud Run without a bucket).
	BlobEphemeral bool
	// PublicURL is the API's public origin, used for local upload URLs.
	// Defaults to the origin of the incoming request.
	PublicURL string
	// GoogleClientID enables "Sign in with Google". VerifyGoogle overrides
	// token verification (tests).
	GoogleClientID string
	VerifyGoogle   GoogleVerifier
}

func New(st *store.Store, opt Options) *Server {
	origins := make(map[string]bool, len(opt.AllowedOrigins))
	for _, o := range opt.AllowedOrigins {
		origins[o] = true
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.SubscriptionHours <= 0 {
		opt.SubscriptionHours = 24
	}
	if opt.SubscriptionPriceKES <= 0 {
		opt.SubscriptionPriceKES = 10
	}
	if opt.Blob == nil {
		dir, err := os.MkdirTemp("", "readly-blob-")
		if err != nil {
			panic(err)
		}
		if opt.Blob, err = blob.NewLocal(dir); err != nil {
			panic(err)
		}
	}
	if opt.MaxAudioBytes <= 0 {
		opt.MaxAudioBytes = 1 << 30
	}
	if opt.VerifyGoogle == nil && opt.GoogleClientID != "" {
		opt.VerifyGoogle = googleIDTokenVerifier(opt.GoogleClientID)
	}
	return &Server{
		blob:           opt.Blob,
		blobEphemeral:  opt.BlobEphemeral,
		maxAudioBytes:  opt.MaxAudioBytes,
		publicURL:      strings.TrimRight(opt.PublicURL, "/"),
		googleClientID: opt.GoogleClientID,
		verifyGoogle:   opt.VerifyGoogle,
		subHours:       opt.SubscriptionHours,
		subPriceKES:    opt.SubscriptionPriceKES,
		cookieSecure:   opt.CookieSecure,
		store:          st,
		adminToken:     opt.AdminToken,
		allowedOrigins: origins,
		maxEPUBBytes:   opt.MaxEPUBBytes,
		maxImageBytes:  opt.MaxImageBytes,
		log:            opt.Logger,
	}
}

func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID, middleware.RealIP, s.requestLogger, middleware.Recoverer, s.cors)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	r.Route("/api/v1", func(r chi.Router) {
		r.Get("/categories", s.listCategories)
		r.Get("/categories/{slug}", s.getCategory)
		r.Get("/categories/{slug}/image", s.categoryImage)

		r.Get("/books", s.listBooks)
		r.Get("/featured/book-of-the-day", s.bookOfTheDay)
		r.Get("/books/{slug}", s.getBook)
		r.Get("/books/{slug}/related", s.relatedBooks)
		r.Get("/books/{slug}/cover", s.bookCover)
		r.Get("/books/{slug}/epub", s.bookEPUB)
		r.Get("/books/{slug}/audio", s.listBookAudio)
		r.Get("/books/{slug}/audio/{id}", s.streamBookAudio)
		r.Put("/uploads/{token}", s.acceptLocalUpload)

		r.Get("/plans", s.plans)
		r.Get("/auth/config", s.authConfig)
		r.Post("/auth/google", s.googleSignIn)
		r.Post("/auth/signup", s.signUp)
		r.Post("/auth/signin", s.signIn)
		r.Post("/auth/logout", s.logout)
		r.Get("/usernames/{name}", s.usernameAvailable)
		r.Get("/avatars/{id}", s.serveAvatar)
		r.Get("/users/{username}", s.publicProfile)

		r.Group(func(r chi.Router) {
			r.Use(s.requireUser)
			r.Get("/me", s.me)
			r.Put("/me/profile", s.updateProfile)
			r.Put("/me/password", s.changePassword)
			r.Get("/me/notifications", s.listNotifications)
			r.Get("/me/notifications/unread", s.unreadNotifications)
			r.Post("/me/notifications/read", s.readNotifications)
			r.Put("/me/avatar", s.uploadAvatar)
			r.Delete("/me/avatar", s.deleteAvatar)
			r.Get("/me/progress", s.listProgress)
			r.Get("/me/progress/{slug}", s.getProgress)
			r.Put("/me/progress/{slug}", s.putProgress)
		})

		r.Route("/community", func(r chi.Router) {
			r.Group(func(r chi.Router) {
				r.Use(s.optionalUser)
				r.Get("/posts", s.listPosts)
				r.Get("/posts/{id}", s.getPost)
			})
			r.Group(func(r chi.Router) {
				r.Use(s.requireUser, s.requireProfile)
				r.Post("/posts", s.createPost)
				r.Put("/posts/{id}", s.updatePost)
				r.Delete("/posts/{id}", s.deletePost)
				r.Post("/posts/{id}/comments", s.createComment)
				r.Delete("/comments/{id}", s.deleteComment)
				r.Put("/posts/{id}/like", s.likePost)
				r.Delete("/posts/{id}/like", s.unlikePost)
				r.Put("/comments/{id}/like", s.likeComment)
				r.Delete("/comments/{id}/like", s.unlikeComment)
				r.Post("/reports", s.createReport)
			})
		})

		r.Route("/admin", func(r chi.Router) {
			r.Use(s.requireAdmin)
			r.Get("/stats", s.adminStats)
			r.Get("/subscribers", s.adminSubscribers)
			r.Get("/trending", s.adminTrending)
			r.Put("/books/{id}/trending", s.adminSetTrending)

			r.Get("/categories", s.listCategories)
			r.Post("/categories", s.adminCreateCategory)
			r.Put("/categories/{id}", s.adminUpdateCategory)
			r.Delete("/categories/{id}", s.adminDeleteCategory)
			r.Put("/categories/{id}/image", s.adminSetCategoryImage)

			r.Post("/epub/inspect", s.adminInspectEPUB)

			r.Get("/books", s.adminListBooks)
			r.Post("/books", s.adminCreateBook)
			r.Get("/books/{id}", s.adminGetBook)
			r.Put("/books/{id}", s.adminUpdateBook)
			r.Delete("/books/{id}", s.adminDeleteBook)
			r.Put("/books/{id}/epub", s.adminReplaceEPUB)
			r.Put("/books/{id}/cover", s.adminReplaceCover)
			r.Get("/books/{id}/cover", s.adminBookCover)
			r.Get("/books/{id}/epub", s.adminBookEPUB)

			r.Get("/books/{id}/audio", s.adminListAudio)
			r.Post("/books/{id}/audio", s.adminCreateAudio)
			r.Put("/books/{id}/audio/order", s.adminReorderAudio)
			r.Post("/audio/{id}/complete", s.adminCompleteAudio)
			r.Put("/audio/{id}", s.adminUpdateAudio)
			r.Delete("/audio/{id}", s.adminDeleteAudio)
			r.Get("/audio/{id}/file", s.adminAudioFile)

			r.Get("/community/stats", s.adminCommunityStats)
			r.Get("/community/reports", s.adminReports)
			r.Post("/community/reports/resolve", s.adminResolveReports)
			r.Get("/community/posts", s.adminListPosts)
			r.Get("/community/posts/{id}", s.adminGetPost)
			r.Put("/community/posts/{id}/status", s.adminSetPostStatus)
			r.Put("/community/comments/{id}/status", s.adminSetCommentStatus)
			r.Get("/users", s.adminListUsers)
			r.Put("/users/{id}/suspension", s.adminSetSuspension)
		})
	})
	return r
}

// ---- middleware -------------------------------------------------------------

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", ww.Status(),
			"bytes", ww.BytesWritten(), "duration", time.Since(start).Round(time.Millisecond))
	})
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && s.allowedOrigins[origin] {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			h.Set("Access-Control-Allow-Credentials", "true")
			h.Set("Access-Control-Expose-Headers", "Content-Length, ETag")
			h.Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireAdmin checks the shared admin bearer token. This is a placeholder
// until admin accounts are added together with user login.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.adminToken)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or invalid admin token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- helpers ----------------------------------------------------------------

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func validUUID(s string) bool { return uuidRE.MatchString(s) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeCodedError adds a machine-readable code the apps can react to.
func writeCodedError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// uploadsDisabled answers 503 when files could not be stored permanently.
func (s *Server) uploadsDisabled(w http.ResponseWriter) bool {
	if s.blobEphemeral {
		writeError(w, http.StatusServiceUnavailable, "file storage is not configured on the server (set BLOB_BUCKET)")
	}
	return s.blobEphemeral
}

// apiBase is the API's public origin, for URLs handed to browsers.
func (s *Server) apiBase(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// storeError writes the HTTP response for a store-layer error.
func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "already exists")
	case errors.Is(err, store.ErrInvalidCategory):
		writeError(w, http.StatusBadRequest, "category does not exist")
	case errors.Is(err, store.ErrInvalidOrder):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error("internal error", "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

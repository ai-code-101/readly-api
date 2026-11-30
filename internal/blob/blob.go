// Package blob stores large files (audiobook chapters, profile pictures)
// outside Postgres: in a local directory during development and in a Google
// Cloud Storage bucket in production.
//
// Large uploads go straight from the browser to storage through a short-lived
// upload URL, so they never pass through the API (Cloud Run caps request
// bodies at 32 MB).
package blob

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

var ErrNotFound = errors.New("blob not found")

// Upload tells a client where and how to PUT a file.
type Upload struct {
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
}

type Store interface {
	// Put writes a (small) object from the server.
	Put(ctx context.Context, key, contentType string, r io.Reader) error
	// UploadURL returns a URL the client can PUT the object to directly.
	// apiBase is the API's public origin (used by the local store).
	UploadURL(ctx context.Context, key, contentType, apiBase string, ttl time.Duration) (*Upload, error)
	// Size returns the stored size of an object, or ErrNotFound.
	Size(ctx context.Context, key string) (int64, error)
	// Serve answers a GET/HEAD for the object: it streams it (with Range
	// support) or redirects to a short-lived download URL.
	Serve(w http.ResponseWriter, r *http.Request, key, contentType, cacheControl string)
	Delete(ctx context.Context, key string) error
}

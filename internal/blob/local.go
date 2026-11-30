package blob

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Local keeps objects under Dir. Upload URLs point back at the API
// (PUT /api/v1/uploads/{token}); the token is signed with a per-process key.
type Local struct {
	Dir    string
	secret []byte
}

func NewLocal(dir string) (*Local, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	return &Local{Dir: dir, secret: secret}, nil
}

// path maps a key to a file inside Dir, refusing anything that escapes it.
func (l *Local) path(key string) (string, error) {
	clean := filepath.Clean("/" + key)
	if clean == "/" || strings.Contains(key, "..") {
		return "", fmt.Errorf("invalid key %q", key)
	}
	return filepath.Join(l.Dir, clean), nil
}

func (l *Local) Put(_ context.Context, key, _ string, r io.Reader) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

type uploadClaims struct {
	Key         string `json:"k"`
	ContentType string `json:"t"`
	Expires     int64  `json:"e"`
}

func (l *Local) sign(payload []byte) string {
	m := hmac.New(sha256.New, l.secret)
	m.Write(payload)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (l *Local) UploadURL(_ context.Context, key, contentType, apiBase string, ttl time.Duration) (*Upload, error) {
	if _, err := l.path(key); err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(uploadClaims{Key: key, ContentType: contentType, Expires: time.Now().Add(ttl).Unix()})
	token := base64.RawURLEncoding.EncodeToString(payload) + "." + l.sign(payload)
	return &Upload{
		URL:     strings.TrimRight(apiBase, "/") + "/api/v1/uploads/" + url.PathEscape(token),
		Method:  http.MethodPut,
		Headers: map[string]string{"Content-Type": contentType},
	}, nil
}

// AcceptUpload handles PUT /api/v1/uploads/{token} for the local store.
func (l *Local) AcceptUpload(w http.ResponseWriter, r *http.Request, token string, maxBytes int64) {
	payloadB64, sig, ok := strings.Cut(token, ".")
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if !ok || err != nil || !hmac.Equal([]byte(sig), []byte(l.sign(payload))) {
		http.Error(w, "invalid upload URL", http.StatusForbidden)
		return
	}
	var c uploadClaims
	if json.Unmarshal(payload, &c) != nil || time.Now().Unix() > c.Expires {
		http.Error(w, "upload URL expired", http.StatusForbidden)
		return
	}
	if err := l.Put(r.Context(), c.Key, c.ContentType, http.MaxBytesReader(w, r.Body, maxBytes)); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "upload failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (l *Local) Size(_ context.Context, key string) (int64, error) {
	p, err := l.path(key)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (l *Local) Serve(w http.ResponseWriter, r *http.Request, key, contentType, cacheControl string) {
	p, err := l.path(key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, filepath.Base(p), st.ModTime(), f)
}

func (l *Local) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

package blob

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"cloud.google.com/go/storage"
)

// GCS stores objects in a Google Cloud Storage bucket. Uploads and downloads
// use V4 signed URLs. On Cloud Run the URLs are signed through the IAM
// Credentials API, so the service account needs "Service Account Token
// Creator" on itself as well as "Storage Object Admin" on the bucket.
type GCS struct {
	client *storage.Client
	bucket *storage.BucketHandle
}

func NewGCS(ctx context.Context, bucket string) (*GCS, error) {
	c, err := storage.NewClient(ctx)
	if err != nil {
		return nil, err
	}
	return &GCS{client: c, bucket: c.Bucket(bucket)}, nil
}

func (g *GCS) Put(ctx context.Context, key, contentType string, r io.Reader) error {
	w := g.bucket.Object(key).NewWriter(ctx)
	w.ContentType = contentType
	if _, err := io.Copy(w, r); err != nil {
		w.Close()
		return err
	}
	return w.Close()
}

func (g *GCS) UploadURL(_ context.Context, key, contentType, _ string, ttl time.Duration) (*Upload, error) {
	u, err := g.bucket.SignedURL(key, &storage.SignedURLOptions{
		Scheme:      storage.SigningSchemeV4,
		Method:      http.MethodPut,
		ContentType: contentType,
		Expires:     time.Now().Add(ttl),
	})
	if err != nil {
		return nil, err
	}
	return &Upload{URL: u, Method: http.MethodPut, Headers: map[string]string{"Content-Type": contentType}}, nil
}

func (g *GCS) Size(ctx context.Context, key string) (int64, error) {
	a, err := g.bucket.Object(key).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return a.Size, nil
}

// Serve redirects to a signed download URL: the browser streams (and seeks)
// straight from Cloud Storage instead of through Cloud Run.
func (g *GCS) Serve(w http.ResponseWriter, r *http.Request, key, _, cacheControl string) {
	u, err := g.bucket.SignedURL(key, &storage.SignedURLOptions{
		Scheme:  storage.SigningSchemeV4,
		Method:  http.MethodGet,
		Expires: time.Now().Add(2 * time.Hour),
	})
	if err != nil {
		http.Error(w, "file unavailable", http.StatusInternalServerError)
		return
	}
	// The redirect itself must not outlive the signature.
	if cacheControl != "" && cacheControl != "no-store" {
		cacheControl = "private, max-age=3600"
	}
	w.Header().Set("Cache-Control", cacheControl)
	http.Redirect(w, r, u, http.StatusFound)
}

func (g *GCS) Delete(ctx context.Context, key string) error {
	err := g.bucket.Object(key).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return err
}

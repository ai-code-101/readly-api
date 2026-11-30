// Package config loads runtime settings from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Addr           string
	DatabaseURL    string
	AdminToken     string
	AllowedOrigins []string
	MaxEPUBBytes   int64
	MaxImageBytes  int64

	SubscriptionHours    int
	SubscriptionPriceKES int
	// CookieSecure marks the session cookie Secure (set true behind HTTPS).
	CookieSecure bool

	// Audiobooks and profile pictures: a Cloud Storage bucket in production
	// (BlobBucket), otherwise a local directory (BlobDir).
	BlobBucket    string
	BlobDir       string
	MaxAudioBytes int64
	// PublicURL is the API's public origin (only needed for local uploads
	// behind a proxy).
	PublicURL string
	// GoogleClientID enables "Sign in with Google".
	GoogleClientID string
}

func Load() (Config, error) {
	cfg := Config{
		Addr:           env("ADDR", ":8080"),
		DatabaseURL:    env("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/readly?sslmode=disable"),
		AdminToken:     os.Getenv("ADMIN_TOKEN"),
		AllowedOrigins: splitList(env("ALLOWED_ORIGINS", "http://localhost:3000,http://localhost:3001")),
		MaxEPUBBytes:   envInt("MAX_EPUB_MB", 100) << 20,
		MaxImageBytes:  envInt("MAX_IMAGE_MB", 10) << 20,
	}
	if cfg.AdminToken == "" {
		return cfg, fmt.Errorf("ADMIN_TOKEN must be set")
	}

	cfg.SubscriptionHours = int(envInt("SUBSCRIPTION_HOURS", 24))
	cfg.SubscriptionPriceKES = int(envInt("SUBSCRIPTION_PRICE_KES", 10))
	cfg.CookieSecure = os.Getenv("COOKIE_SECURE") == "true"
	cfg.BlobBucket = os.Getenv("BLOB_BUCKET")
	cfg.BlobDir = env("BLOB_DIR", "data/blob")
	cfg.MaxAudioBytes = envInt("MAX_AUDIO_MB", 1024) << 20
	cfg.PublicURL = os.Getenv("PUBLIC_URL")
	cfg.GoogleClientID = os.Getenv("GOOGLE_CLIENT_ID")
	return cfg, nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

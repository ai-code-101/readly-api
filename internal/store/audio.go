package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// AudioTrack is one audiobook chapter.
type AudioTrack struct {
	ID              string    `json:"id"`
	BookID          string    `json:"bookId"`
	Position        int       `json:"position"`
	Title           string    `json:"title"`
	StorageKey      string    `json:"-"`
	MimeType        string    `json:"mimeType"`
	SizeBytes       int64     `json:"sizeBytes"`
	DurationSeconds int       `json:"durationSeconds"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"createdAt"`
}

const audioCols = `id, book_id, position, title, storage_key, mime_type, size_bytes, duration_seconds, status, created_at`

func scanAudio(row pgx.Row) (*AudioTrack, error) {
	var a AudioTrack
	err := row.Scan(&a.ID, &a.BookID, &a.Position, &a.Title, &a.StorageKey, &a.MimeType, &a.SizeBytes,
		&a.DurationSeconds, &a.Status, &a.CreatedAt)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	return &a, nil
}

// ListAudio returns a book's chapters in order; readyOnly hides unfinished uploads.
func (s *Store) ListAudio(ctx context.Context, bookID string, readyOnly bool) ([]AudioTrack, error) {
	q := `SELECT ` + audioCols + ` FROM audio_tracks WHERE book_id = $1`
	if readyOnly {
		q += ` AND status = 'ready'`
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY position, created_at`, bookID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AudioTrack{}
	for rows.Next() {
		a, err := scanAudio(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (s *Store) GetAudio(ctx context.Context, id string) (*AudioTrack, error) {
	return scanAudio(s.pool.QueryRow(ctx, `SELECT `+audioCols+` FROM audio_tracks WHERE id = $1`, id))
}

// CreateAudio adds a pending chapter at the end of the book's list.
func (s *Store) CreateAudio(ctx context.Context, bookID, title, key, mimeType string, duration int) (*AudioTrack, error) {
	a, err := scanAudio(s.pool.QueryRow(ctx, `
		INSERT INTO audio_tracks (book_id, position, title, storage_key, mime_type, duration_seconds)
		VALUES ($1, coalesce((SELECT max(position) + 1 FROM audio_tracks WHERE book_id = $1), 1), $2, $3, $4, $5)
		RETURNING `+audioCols, bookID, title, key, mimeType, duration))
	if err != nil && isForeignKeyViolation(err) {
		return nil, ErrNotFound
	}
	return a, err
}

// MarkAudioReady records the uploaded size and publishes the chapter.
func (s *Store) MarkAudioReady(ctx context.Context, id string, size int64) (*AudioTrack, error) {
	return scanAudio(s.pool.QueryRow(ctx, `UPDATE audio_tracks SET status = 'ready', size_bytes = $2
		WHERE id = $1 RETURNING `+audioCols, id, size))
}

type AudioUpdate struct {
	Title           *string `json:"title"`
	DurationSeconds *int    `json:"durationSeconds"`
}

func (s *Store) UpdateAudio(ctx context.Context, id string, in AudioUpdate) (*AudioTrack, error) {
	return scanAudio(s.pool.QueryRow(ctx, `UPDATE audio_tracks
		SET title = coalesce($2, title), duration_seconds = coalesce($3, duration_seconds)
		WHERE id = $1 RETURNING `+audioCols, id, in.Title, in.DurationSeconds))
}

// ReorderAudio sets the chapter order; ids must be exactly the book's chapters.
func (s *Store) ReorderAudio(ctx context.Context, bookID string, ids []string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM audio_tracks WHERE book_id = $1`, bookID).Scan(&n); err != nil {
			return err
		}
		if n != len(ids) {
			return ErrInvalidOrder
		}
		for i, id := range ids {
			tag, err := tx.Exec(ctx, `UPDATE audio_tracks SET position = $3 WHERE id = $1 AND book_id = $2`, id, bookID, i+1)
			if err != nil {
				return notFoundIfMissing(err)
			}
			if tag.RowsAffected() != 1 {
				return ErrInvalidOrder
			}
		}
		return nil
	})
}

var ErrInvalidOrder = errors.New("order must list every chapter of the book exactly once")

// DeleteAudio removes a chapter and returns its storage key so the file can be deleted.
func (s *Store) DeleteAudio(ctx context.Context, id string) (string, error) {
	var key string
	err := s.pool.QueryRow(ctx, `DELETE FROM audio_tracks WHERE id = $1 RETURNING storage_key`, id).Scan(&key)
	return key, notFoundIfMissing(err)
}

// AudioKeysForBook lists every stored chapter of a book (for cleanup on delete).
func (s *Store) AudioKeysForBook(ctx context.Context, bookID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT storage_key FROM audio_tracks WHERE book_id = $1`, bookID)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

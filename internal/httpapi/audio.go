package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/ai-code-101/readly-api/internal/blob"
	"github.com/ai-code-101/readly-api/internal/store"
)

// Accepted audiobook formats and the file extension stored for each.
var audioTypes = map[string]string{
	"audio/mpeg":  "mp3",
	"audio/mp3":   "mp3",
	"audio/mp4":   "m4a",
	"audio/x-m4a": "m4a",
	"audio/aac":   "aac",
	"audio/ogg":   "ogg",
	"audio/webm":  "webm",
	"audio/wav":   "wav",
	"audio/x-wav": "wav",
}

type audioView struct {
	store.AudioTrack
	URL string `json:"url"`
}

// ---- public -------------------------------------------------------------------

// listBookAudio returns a published book's audiobook chapters.
func (s *Server) listBookAudio(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	b, err := s.store.GetBookBySlug(r.Context(), slug, false)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	tracks, err := s.store.ListAudio(r.Context(), b.ID, true)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]audioView, len(tracks))
	for i, t := range tracks {
		out[i] = audioView{AudioTrack: t, URL: "/api/v1/books/" + url.PathEscape(slug) + "/audio/" + t.ID}
	}
	writeJSON(w, http.StatusOK, out)
}

// streamBookAudio serves one chapter (Range requests supported; on Cloud
// Storage the player is redirected to a signed URL).
//
// TODO(paywall): like bookEPUB, entitlement is checked by the reader app today.
func (s *Server) streamBookAudio(w http.ResponseWriter, r *http.Request) {
	b, err := s.store.GetBookBySlug(r.Context(), chi.URLParam(r, "slug"), false)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	id := chi.URLParam(r, "id")
	if !validUUID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	t, err := s.store.GetAudio(r.Context(), id)
	if err != nil || t.BookID != b.ID || t.Status != "ready" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	s.blob.Serve(w, r, t.StorageKey, t.MimeType, "private, max-age=86400")
}

// acceptLocalUpload receives direct uploads when files are stored locally.
func (s *Server) acceptLocalUpload(w http.ResponseWriter, r *http.Request) {
	l, ok := s.blob.(*blob.Local)
	if !ok {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	l.AcceptUpload(w, r, chi.URLParam(r, "token"), s.maxAudioBytes)
}

// ---- admin --------------------------------------------------------------------

func (s *Server) adminAudioView(t store.AudioTrack) audioView {
	return audioView{AudioTrack: t, URL: "/api/v1/admin/audio/" + t.ID + "/file"}
}

func (s *Server) adminListAudio(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	if _, err := s.store.GetBook(r.Context(), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	tracks, err := s.store.ListAudio(r.Context(), id, false)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]audioView, len(tracks))
	for i, t := range tracks {
		out[i] = s.adminAudioView(t)
	}
	writeJSON(w, http.StatusOK, out)
}

type newAudioRequest struct {
	Title           string `json:"title"`
	ContentType     string `json:"contentType"`
	DurationSeconds int    `json:"durationSeconds"`
	SizeBytes       int64  `json:"sizeBytes"`
}

// adminCreateAudio registers a chapter and returns where to upload its file.
// The admin app then PUTs the file to upload.url and calls .../complete.
func (s *Server) adminCreateAudio(w http.ResponseWriter, r *http.Request) {
	if s.uploadsDisabled(w) {
		return
	}
	bookID, ok := s.idParam(w, r)
	if !ok {
		return
	}
	var in newAudioRequest
	if !decodeJSON(w, r, &in) {
		return
	}
	in.Title = strings.TrimSpace(in.Title)
	ct := strings.ToLower(strings.TrimSpace(strings.Split(in.ContentType, ";")[0]))
	ext, okType := audioTypes[ct]
	switch {
	case in.Title == "":
		writeError(w, http.StatusBadRequest, "chapter title is required")
		return
	case !okType:
		writeError(w, http.StatusBadRequest, "unsupported audio format (use MP3, M4A, AAC, OGG, WebM or WAV)")
		return
	case in.SizeBytes > s.maxAudioBytes:
		writeError(w, http.StatusRequestEntityTooLarge, "audio file is too large")
		return
	case in.DurationSeconds < 0:
		in.DurationSeconds = 0
	}
	key := "audio/" + bookID + "/" + uuid.NewString() + "." + ext
	t, err := s.store.CreateAudio(r.Context(), bookID, in.Title, key, ct, in.DurationSeconds)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	up, err := s.blob.UploadURL(r.Context(), key, ct, s.apiBase(r), time.Hour)
	if err != nil {
		_, _ = s.store.DeleteAudio(r.Context(), t.ID)
		s.log.Error("upload url", "err", err)
		writeError(w, http.StatusInternalServerError, "could not prepare the upload")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"track": s.adminAudioView(*t), "upload": up})
}

func (s *Server) audioIDParam(w http.ResponseWriter, r *http.Request) (*store.AudioTrack, bool) {
	id, ok := s.idParam(w, r)
	if !ok {
		return nil, false
	}
	t, err := s.store.GetAudio(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return nil, false
	}
	return t, true
}

// adminCompleteAudio checks the file arrived and publishes the chapter.
func (s *Server) adminCompleteAudio(w http.ResponseWriter, r *http.Request) {
	t, ok := s.audioIDParam(w, r)
	if !ok {
		return
	}
	size, err := s.blob.Size(r.Context(), t.StorageKey)
	if errors.Is(err, blob.ErrNotFound) || size == 0 {
		writeError(w, http.StatusConflict, "the audio file has not been uploaded yet")
		return
	}
	if err != nil {
		s.log.Error("blob size", "err", err)
		writeError(w, http.StatusInternalServerError, "could not check the upload")
		return
	}
	t, err = s.store.MarkAudioReady(r.Context(), t.ID, size)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.adminAudioView(*t))
}

func (s *Server) adminUpdateAudio(w http.ResponseWriter, r *http.Request) {
	t, ok := s.audioIDParam(w, r)
	if !ok {
		return
	}
	var in store.AudioUpdate
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Title != nil {
		*in.Title = strings.TrimSpace(*in.Title)
		if *in.Title == "" {
			writeError(w, http.StatusBadRequest, "chapter title is required")
			return
		}
	}
	if in.DurationSeconds != nil && *in.DurationSeconds < 0 {
		writeError(w, http.StatusBadRequest, "duration cannot be negative")
		return
	}
	t, err := s.store.UpdateAudio(r.Context(), t.ID, in)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, s.adminAudioView(*t))
}

func (s *Server) adminReorderAudio(w http.ResponseWriter, r *http.Request) {
	bookID, ok := s.idParam(w, r)
	if !ok {
		return
	}
	var in struct {
		IDs []string `json:"ids"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if err := s.store.ReorderAudio(r.Context(), bookID, in.IDs); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.adminListAudio(w, r)
}

func (s *Server) adminDeleteAudio(w http.ResponseWriter, r *http.Request) {
	t, ok := s.audioIDParam(w, r)
	if !ok {
		return
	}
	key, err := s.store.DeleteAudio(r.Context(), t.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.blob.Delete(r.Context(), key); err != nil {
		s.log.Warn("delete audio file", "key", key, "err", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminAudioFile lets the admin preview any chapter, including unpublished books.
func (s *Server) adminAudioFile(w http.ResponseWriter, r *http.Request) {
	t, ok := s.audioIDParam(w, r)
	if !ok {
		return
	}
	s.blob.Serve(w, r, t.StorageKey, t.MimeType, "no-store")
}

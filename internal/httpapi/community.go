package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-code-101/readly-api/internal/store"
)

// Posting limits per reader, to slow down spam.
const (
	maxPostsPerHour    = 10
	maxCommentsPerHour = 60
)

type postBookView struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Author   string `json:"author"`
	ThumbURL string `json:"thumbUrl"`
}

type postView struct {
	store.Post
	Author authorView    `json:"author"`
	Book   *postBookView `json:"book"`
	Mine   bool          `json:"mine"`
}

func viewPost(p store.Post, viewer string) postView {
	v := postView{Post: p, Author: viewAuthor(p.Author), Mine: viewer != "" && viewer == p.Author.ID}
	if p.Book != nil {
		v.Book = &postBookView{Slug: p.Book.Slug, Title: p.Book.Title, Author: p.Book.Author}
		if p.Book.CoverVersion != "" {
			v.Book.ThumbURL = "/api/v1/books/" + url.PathEscape(p.Book.Slug) + "/cover?size=thumb&v=" + p.Book.CoverVersion
		}
	}
	return v
}

type commentView struct {
	store.Comment
	Author authorView `json:"author"`
	Mine   bool       `json:"mine"`
}

func viewComment(c store.Comment, viewer string) commentView {
	return commentView{Comment: c, Author: viewAuthor(c.Author), Mine: viewer != "" && viewer == c.Author.ID}
}

func pageParams(r *http.Request) (int, int) {
	q := r.URL.Query()
	p, _ := strconv.Atoi(q.Get("page"))
	ps, _ := strconv.Atoi(q.Get("pageSize"))
	return p, ps
}

func (s *Server) writePosts(w http.ResponseWriter, r *http.Request, f store.PostFilter) {
	posts, total, err := s.store.ListPosts(r.Context(), f)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]postView, len(posts))
	for i, p := range posts {
		out[i] = viewPost(p, f.Viewer)
	}
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize <= 0 || f.PageSize > 50 {
		f.PageSize = 20
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, page[postView]{Items: out, Total: total, Page: f.Page, PageSize: f.PageSize})
}

// listPosts is the community feed; ?book=<slug> limits it to one book's
// discussion and ?user=<username> to one reader's posts.
func (s *Server) listPosts(w http.ResponseWriter, r *http.Request) {
	p, ps := pageParams(r)
	q := r.URL.Query()
	s.writePosts(w, r, store.PostFilter{
		Viewer: viewerID(r), BookSlug: q.Get("book"), Username: q.Get("user"), Sort: q.Get("sort"), Page: p, PageSize: ps,
	})
}

type notificationView struct {
	store.Notification
	Actor authorView `json:"actor"`
}

// listNotifications returns the reader's recent community activity and unread count.
func (s *Server) listNotifications(w http.ResponseWriter, r *http.Request) {
	items, unread, err := s.store.ListNotifications(r.Context(), currentUser(r).ID, 50)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]notificationView, len(items))
	for i, n := range items {
		out[i] = notificationView{Notification: n, Actor: viewAuthor(n.Actor)}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "unread": unread})
}

func (s *Server) unreadNotifications(w http.ResponseWriter, r *http.Request) {
	n, err := s.store.UnreadNotifications(r.Context(), currentUser(r).ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]int{"unread": n})
}

func (s *Server) readNotifications(w http.ResponseWriter, r *http.Request) {
	if err := s.store.MarkNotificationsRead(r.Context(), currentUser(r).ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// getPost returns a post with its comments.
func (s *Server) getPost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	viewer := viewerID(r)
	p, err := s.store.GetPost(r.Context(), id, viewer, false)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	cs, err := s.store.ListComments(r.Context(), id, viewer, false)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]commentView, len(cs))
	for i, c := range cs {
		out[i] = viewComment(c, viewer)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"post": viewPost(*p, viewer), "comments": out})
}

type postInput struct {
	Body     string `json:"body"`
	Spoiler  bool   `json:"spoiler"`
	BookSlug string `json:"bookSlug"`
}

// cleanBody trims text and enforces a length limit, returning an error message or "".
func cleanBody(body *string, max int, what string) string {
	*body = strings.TrimSpace(strings.ReplaceAll(*body, "\r\n", "\n"))
	switch n := utf8.RuneCountInString(*body); {
	case n == 0:
		return "write something first"
	case n > max:
		return what + " is too long (max " + strconv.Itoa(max) + " characters)"
	}
	return ""
}

func (s *Server) rateLimited(w http.ResponseWriter, r *http.Request, target string, limit int) bool {
	n, err := s.store.RecentCount(r.Context(), target, currentUser(r).ID, time.Hour)
	if err != nil {
		s.storeError(w, r, err)
		return true
	}
	if n >= limit {
		w.Header().Set("Retry-After", "3600")
		writeError(w, http.StatusTooManyRequests, "you're posting a lot — please wait a while and try again")
		return true
	}
	return false
}

func (s *Server) createPost(w http.ResponseWriter, r *http.Request) {
	var in postInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if msg := cleanBody(&in.Body, 5000, "post"); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if s.rateLimited(w, r, "post", maxPostsPerHour) {
		return
	}
	u := currentUser(r)
	p, err := s.store.CreatePost(r.Context(), u.ID, strings.TrimSpace(in.BookSlug), in.Body, in.Spoiler)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "that book does not exist")
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewPost(*p, u.ID))
}

func (s *Server) updatePost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	var in struct {
		Body    string `json:"body"`
		Spoiler bool   `json:"spoiler"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if msg := cleanBody(&in.Body, 5000, "post"); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	u := currentUser(r)
	p, err := s.store.UpdatePost(r.Context(), id, u.ID, in.Body, in.Spoiler)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewPost(*p, u.ID))
}

func (s *Server) deletePost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteOwnPost(r.Context(), id, currentUser(r).ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) createComment(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	var in struct {
		Body string `json:"body"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if msg := cleanBody(&in.Body, 2000, "comment"); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if s.rateLimited(w, r, "comment", maxCommentsPerHour) {
		return
	}
	u := currentUser(r)
	c, err := s.store.CreateComment(r.Context(), id, u.ID, in.Body)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewComment(*c, u.ID))
}

func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteOwnComment(r.Context(), id, currentUser(r).ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setLike(target string, like bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.idParam(w, r)
		if !ok {
			return
		}
		n, err := s.store.SetLike(r.Context(), target, id, currentUser(r).ID, like)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"likeCount": n, "likedByMe": like})
	}
}

func (s *Server) likePost(w http.ResponseWriter, r *http.Request)   { s.setLike("post", true)(w, r) }
func (s *Server) unlikePost(w http.ResponseWriter, r *http.Request) { s.setLike("post", false)(w, r) }
func (s *Server) likeComment(w http.ResponseWriter, r *http.Request) {
	s.setLike("comment", true)(w, r)
}
func (s *Server) unlikeComment(w http.ResponseWriter, r *http.Request) {
	s.setLike("comment", false)(w, r)
}

func (s *Server) createReport(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TargetType string `json:"targetType"`
		TargetID   string `json:"targetId"`
		Reason     string `json:"reason"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	in.Reason = strings.TrimSpace(in.Reason)
	switch {
	case in.TargetType != "post" && in.TargetType != "comment":
		writeError(w, http.StatusBadRequest, `targetType must be "post" or "comment"`)
		return
	case !validUUID(in.TargetID):
		writeError(w, http.StatusNotFound, "not found")
		return
	case utf8.RuneCountInString(in.Reason) > 500:
		writeError(w, http.StatusBadRequest, "reason is too long (max 500 characters)")
		return
	}
	if err := s.store.CreateReport(r.Context(), currentUser(r).ID, in.TargetType, in.TargetID, in.Reason); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- admin moderation ------------------------------------------------------------

func (s *Server) adminCommunityStats(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.CommunityStats(r.Context())
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

type reportedView struct {
	store.ReportedItem
	Author authorView `json:"author"`
}

func (s *Server) adminReports(w http.ResponseWriter, r *http.Request) {
	items, err := s.store.ListReported(r.Context(), r.URL.Query().Get("status"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]reportedView, len(items))
	for i, it := range items {
		a := it.Author
		a.ID = it.AuthorID
		out[i] = reportedView{ReportedItem: it, Author: viewAuthor(a)}
	}
	writeJSON(w, http.StatusOK, out)
}

// adminResolveReports closes the reports on a post or comment: "hide" hides it,
// "dismiss" keeps it visible.
func (s *Server) adminResolveReports(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TargetType string `json:"targetType"`
		TargetID   string `json:"targetId"`
		Action     string `json:"action"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if (in.TargetType != "post" && in.TargetType != "comment") || !validUUID(in.TargetID) {
		writeError(w, http.StatusBadRequest, "invalid target")
		return
	}
	resolution := "dismissed"
	switch in.Action {
	case "hide":
		resolution = "actioned"
		var err error
		if in.TargetType == "post" {
			err = s.store.SetPostStatus(r.Context(), in.TargetID, "hidden")
		} else {
			err = s.store.SetCommentStatus(r.Context(), in.TargetID, "hidden")
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.storeError(w, r, err)
			return
		}
	case "dismiss":
	default:
		writeError(w, http.StatusBadRequest, `action must be "hide" or "dismiss"`)
		return
	}
	if err := s.store.ResolveReports(r.Context(), in.TargetType, in.TargetID, resolution); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminListPosts(w http.ResponseWriter, r *http.Request) {
	p, ps := pageParams(r)
	q := r.URL.Query()
	s.writePosts(w, r, store.PostFilter{
		Admin: true, Status: q.Get("status"), BookSlug: q.Get("book"), Username: q.Get("user"), Page: p, PageSize: ps,
	})
}

func (s *Server) adminGetPost(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	p, err := s.store.GetPost(r.Context(), id, "", true)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	cs, err := s.store.ListComments(r.Context(), id, "", true)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]commentView, len(cs))
	for i, c := range cs {
		out[i] = viewComment(c, "")
	}
	writeJSON(w, http.StatusOK, map[string]any{"post": viewPost(*p, ""), "comments": out})
}

func decodeStatus(w http.ResponseWriter, r *http.Request) (string, bool) {
	var in struct {
		Status string `json:"status"`
	}
	if !decodeJSON(w, r, &in) {
		return "", false
	}
	if in.Status != "visible" && in.Status != "hidden" && in.Status != "deleted" {
		writeError(w, http.StatusBadRequest, `status must be "visible", "hidden" or "deleted"`)
		return "", false
	}
	return in.Status, true
}

func (s *Server) adminSetPostStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	status, ok := decodeStatus(w, r)
	if !ok {
		return
	}
	if err := s.store.SetPostStatus(r.Context(), id, status); err != nil {
		s.storeError(w, r, err)
		return
	}
	// Hiding or deleting settles any open reports about it.
	if status != "visible" {
		if err := s.store.ResolveReports(r.Context(), "post", id, "actioned"); err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminSetCommentStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	status, ok := decodeStatus(w, r)
	if !ok {
		return
	}
	if err := s.store.SetCommentStatus(r.Context(), id, status); err != nil {
		s.storeError(w, r, err)
		return
	}
	// Hiding or deleting settles any open reports about it.
	if status != "visible" {
		if err := s.store.ResolveReports(r.Context(), "comment", id, "actioned"); err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type adminUserView struct {
	store.AdminUserRow
	AvatarURL string `json:"avatarUrl"`
}

func (s *Server) adminListUsers(w http.ResponseWriter, r *http.Request) {
	p, ps := pageParams(r)
	rows, total, err := s.store.ListUsers(r.Context(), r.URL.Query().Get("q"), p, ps)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	out := make([]adminUserView, len(rows))
	for i, u := range rows {
		out[i] = adminUserView{AdminUserRow: u, AvatarURL: avatarURL(u.ID, u.AvatarVersion)}
	}
	if p < 1 {
		p = 1
	}
	if ps <= 0 || ps > 100 {
		ps = 25
	}
	writeJSON(w, http.StatusOK, page[adminUserView]{Items: out, Total: total, Page: p, PageSize: ps})
}

func (s *Server) adminSetSuspension(w http.ResponseWriter, r *http.Request) {
	id, ok := s.idParam(w, r)
	if !ok {
		return
	}
	var in struct {
		Suspended bool `json:"suspended"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	u, err := s.store.SetSuspended(r.Context(), id, in.Suspended)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, viewUser(u))
}

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Author is the public identity shown on posts and comments.
type Author struct {
	ID            string `json:"-"`
	Username      string `json:"username"`
	DisplayName   string `json:"displayName"`
	AvatarVersion string `json:"-"`
}

type PostBook struct {
	Slug         string `json:"slug"`
	Title        string `json:"title"`
	Author       string `json:"author"`
	CoverVersion string `json:"-"`
}

type Post struct {
	ID           string     `json:"id"`
	Body         string     `json:"body"`
	Spoiler      bool       `json:"spoiler"`
	Status       string     `json:"status"`
	LikeCount    int        `json:"likeCount"`
	CommentCount int        `json:"commentCount"`
	LikedByMe    bool       `json:"likedByMe"`
	EditedAt     *time.Time `json:"editedAt"`
	CreatedAt    time.Time  `json:"createdAt"`
	Author       Author     `json:"author"`
	Book         *PostBook  `json:"book"`
}

type Comment struct {
	ID        string    `json:"id"`
	PostID    string    `json:"postId"`
	Body      string    `json:"body"`
	Status    string    `json:"status"`
	LikeCount int       `json:"likeCount"`
	LikedByMe bool      `json:"likedByMe"`
	CreatedAt time.Time `json:"createdAt"`
	Author    Author    `json:"author"`
}

var ErrForbidden = errors.New("forbidden")

// postSelect takes the viewer's user id (or ”) as $1.
const postSelect = `
SELECT p.id, p.body, p.spoiler, p.status, p.like_count, p.comment_count,
       EXISTS (SELECT 1 FROM post_likes l WHERE l.post_id = p.id AND l.user_id::text = $1),
       p.edited_at, p.created_at,
       u.id, coalesce(u.username, ''), u.display_name, coalesce(u.avatar_version, ''),
       b.slug, b.title, b.author, coalesce(left(cf.sha256, 12), '')
FROM posts p
JOIN users u ON u.id = p.user_id
LEFT JOIN books b ON b.id = p.book_id
LEFT JOIN files cf ON cf.id = b.cover_file_id`

func scanPost(row pgx.Row) (*Post, error) {
	var p Post
	var bSlug, bTitle, bAuthor, bCover *string
	err := row.Scan(&p.ID, &p.Body, &p.Spoiler, &p.Status, &p.LikeCount, &p.CommentCount, &p.LikedByMe,
		&p.EditedAt, &p.CreatedAt,
		&p.Author.ID, &p.Author.Username, &p.Author.DisplayName, &p.Author.AvatarVersion,
		&bSlug, &bTitle, &bAuthor, &bCover)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	if bSlug != nil {
		p.Book = &PostBook{Slug: *bSlug, Title: *bTitle, Author: *bAuthor, CoverVersion: *bCover}
	}
	return &p, nil
}

type PostFilter struct {
	Viewer   string // user id, for likedByMe
	BookSlug string
	Username string
	Status   string // admin: visible | hidden | deleted | "" (any but deleted); public lists always use visible
	Admin    bool
	Sort     string // "latest" (default) or "popular": most liked/discussed in the last 30 days
	Page     int
	PageSize int
}

// ListPosts returns newest-first posts matching f.
func (s *Store) ListPosts(ctx context.Context, f PostFilter) ([]Post, int, error) {
	args := []any{f.Viewer}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	var where []string
	switch {
	case !f.Admin:
		where = append(where, "p.status = 'visible'", "(p.book_id IS NULL OR b.status = 'published')")
	case f.Status != "":
		where = append(where, "p.status = "+arg(f.Status))
	default:
		where = append(where, "p.status <> 'deleted'")
	}
	if f.BookSlug != "" {
		where = append(where, "b.slug = "+arg(f.BookSlug))
	}
	if f.Username != "" {
		where = append(where, "lower(u.username) = lower("+arg(f.Username)+")")
	}
	whereSQL := " WHERE " + strings.Join(where, " AND ")
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM posts p JOIN users u ON u.id = p.user_id
		LEFT JOIN books b ON b.id = p.book_id`+whereSQL+` AND $1::text IS NOT NULL`, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if f.PageSize <= 0 || f.PageSize > 50 {
		f.PageSize = 20
	}
	if f.Page < 1 {
		f.Page = 1
	}
	order := "p.created_at DESC, p.id"
	if f.Sort == "popular" {
		order = "(p.created_at > now() - interval '30 days') DESC, p.like_count + 2 * p.comment_count DESC, p.created_at DESC, p.id"
	}
	limit, offset := arg(f.PageSize), arg((f.Page-1)*f.PageSize)
	rows, err := s.pool.Query(ctx, postSelect+whereSQL+" ORDER BY "+order+" LIMIT "+limit+" OFFSET "+offset, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Post{}
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *p)
	}
	return out, total, rows.Err()
}

// GetPost returns a post; non-admins only see visible ones.
func (s *Store) GetPost(ctx context.Context, id, viewer string, admin bool) (*Post, error) {
	q := postSelect + ` WHERE p.id = $2`
	if !admin {
		q += ` AND p.status = 'visible'`
	}
	return scanPost(s.pool.QueryRow(ctx, q, viewer, id))
}

// CreatePost publishes a post, optionally about a (published) book.
func (s *Store) CreatePost(ctx context.Context, userID, bookSlug, body string, spoiler bool) (*Post, error) {
	var id string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO posts (user_id, book_id, body, spoiler)
			SELECT $1, b.id, $3, $4 FROM (SELECT NULL) x
			LEFT JOIN books b ON b.slug = $2 AND b.status = 'published'
			WHERE $2 = '' OR b.id IS NOT NULL
			RETURNING id`, userID, bookSlug, body, spoiler).Scan(&id)
		if err != nil {
			return notFoundIfMissing(err)
		}
		return notifyMentions(ctx, tx, body, userID, id, nil)
	})
	if err != nil {
		return nil, err
	}
	return s.GetPost(ctx, id, userID, false)
}

// UpdatePost edits the author's own visible post.
func (s *Store) UpdatePost(ctx context.Context, id, userID, body string, spoiler bool) (*Post, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE posts SET body = $3, spoiler = $4, edited_at = now()
		WHERE id = $1 AND user_id = $2 AND status = 'visible'`, id, userID, body, spoiler)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	return s.GetPost(ctx, id, userID, false)
}

// DeleteOwnPost removes the author's own post.
func (s *Store) DeleteOwnPost(ctx context.Context, id, userID string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE posts SET status = 'deleted' WHERE id = $1 AND user_id = $2 AND status <> 'deleted'`, id, userID)
	if err != nil {
		return notFoundIfMissing(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetPostStatus is the moderator action (visible / hidden / deleted).
func (s *Store) SetPostStatus(ctx context.Context, id, status string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE posts SET status = $2 WHERE id = $1`, id, status)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return notFoundIfMissing(err)
}

// ---- comments --------------------------------------------------------------

const commentSelect = `
SELECT c.id, c.post_id, c.body, c.status, c.like_count,
       EXISTS (SELECT 1 FROM comment_likes l WHERE l.comment_id = c.id AND l.user_id::text = $1),
       c.created_at,
       u.id, coalesce(u.username, ''), u.display_name, coalesce(u.avatar_version, '')
FROM comments c
JOIN users u ON u.id = c.user_id`

func scanComment(row pgx.Row) (*Comment, error) {
	var c Comment
	err := row.Scan(&c.ID, &c.PostID, &c.Body, &c.Status, &c.LikeCount, &c.LikedByMe, &c.CreatedAt,
		&c.Author.ID, &c.Author.Username, &c.Author.DisplayName, &c.Author.AvatarVersion)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	return &c, nil
}

// ListComments returns a post's comments, oldest first.
func (s *Store) ListComments(ctx context.Context, postID, viewer string, admin bool) ([]Comment, error) {
	q := commentSelect + ` WHERE c.post_id = $2`
	if admin {
		q += ` AND c.status <> 'deleted'`
	} else {
		q += ` AND c.status = 'visible'`
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY c.created_at, c.id`, viewer, postID)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	defer rows.Close()
	out := []Comment{}
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// recountComments keeps posts.comment_count equal to its visible comments.
func recountComments(ctx context.Context, q querier, postID string) error {
	_, err := q.Exec(ctx, `UPDATE posts SET comment_count =
		(SELECT count(*) FROM comments WHERE post_id = $1 AND status = 'visible') WHERE id = $1`, postID)
	return err
}

func (s *Store) CreateComment(ctx context.Context, postID, userID, body string) (*Comment, error) {
	var id string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var owner string
		err := tx.QueryRow(ctx, `INSERT INTO comments (post_id, user_id, body)
			SELECT id, $2, $3 FROM posts WHERE id = $1 AND status = 'visible'
			RETURNING id, (SELECT user_id::text FROM posts WHERE id = $1)`, postID, userID, body).Scan(&id, &owner)
		if err != nil {
			return notFoundIfMissing(err)
		}
		if err := recountComments(ctx, tx, postID); err != nil {
			return err
		}
		// The post's author hears about the comment; earlier commenters about the reply.
		if err := notify(ctx, tx, "comment", userID, postID, &id, []string{owner}); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT user_id::text FROM comments
			WHERE post_id = $1 AND status = 'visible' AND user_id::text <> $2 AND id <> $3`, postID, owner, id)
		if err != nil {
			return err
		}
		others, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if err := notify(ctx, tx, "reply", userID, postID, &id, others); err != nil {
			return err
		}
		return notifyMentions(ctx, tx, body, userID, postID, &id)
	})
	if err != nil {
		return nil, err
	}
	return scanComment(s.pool.QueryRow(ctx, commentSelect+` WHERE c.id = $2`, userID, id))
}

// setCommentStatus changes a comment's status; ownerID restricts it to the author.
func (s *Store) setCommentStatus(ctx context.Context, id, ownerID, status string) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		var postID string
		err := tx.QueryRow(ctx, `UPDATE comments SET status = $3 WHERE id = $1 AND ($2 = '' OR user_id::text = $2)
			AND status <> 'deleted' RETURNING post_id`, id, ownerID, status).Scan(&postID)
		if err != nil {
			return notFoundIfMissing(err)
		}
		return recountComments(ctx, tx, postID)
	})
}

func (s *Store) DeleteOwnComment(ctx context.Context, id, userID string) error {
	return s.setCommentStatus(ctx, id, userID, "deleted")
}

func (s *Store) SetCommentStatus(ctx context.Context, id, status string) error {
	return s.setCommentStatus(ctx, id, "", status)
}

// ---- likes -----------------------------------------------------------------

// SetLike likes or unlikes a visible post or comment and returns the new like count.
func (s *Store) SetLike(ctx context.Context, target, id, userID string, like bool) (int, error) {
	table, likes, col := "posts", "post_likes", "post_id"
	if target == "comment" {
		table, likes, col = "comments", "comment_likes", "comment_id"
	}
	var count int
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE id = $1 AND status = 'visible')`, table), id).
			Scan(&exists); err != nil {
			return notFoundIfMissing(err)
		}
		if !exists {
			return ErrNotFound
		}
		var err error
		if like {
			var tag pgconn.CommandTag
			tag, err = tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (%s, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, likes, col), id, userID)
			if err == nil && tag.RowsAffected() == 1 {
				err = notifyLike(ctx, tx, target, id, userID)
			}
		} else {
			_, err = tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s = $1 AND user_id = $2`, likes, col), id, userID)
		}
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, fmt.Sprintf(`UPDATE %s SET like_count = (SELECT count(*) FROM %s WHERE %s = $1)
			WHERE id = $1 RETURNING like_count`, table, likes, col), id).Scan(&count)
	})
	return count, err
}

// notifyLike tells the author of a post or comment that userID liked it.
func notifyLike(ctx context.Context, q querier, target, id, userID string) error {
	var owner, postID string
	var commentID *string
	if target == "comment" {
		cid := id
		commentID = &cid
		if err := q.QueryRow(ctx, `SELECT user_id::text, post_id::text FROM comments WHERE id = $1`, id).Scan(&owner, &postID); err != nil {
			return err
		}
		return notify(ctx, q, "like_comment", userID, postID, commentID, []string{owner})
	}
	if err := q.QueryRow(ctx, `SELECT user_id::text FROM posts WHERE id = $1`, id).Scan(&owner); err != nil {
		return err
	}
	return notify(ctx, q, "like_post", userID, id, nil, []string{owner})
}

// ---- rate limits -----------------------------------------------------------

// RecentCount counts the user's posts or comments created in the last window.
func (s *Store) RecentCount(ctx context.Context, target, userID string, window time.Duration) (int, error) {
	table := "posts"
	if target == "comment" {
		table = "comments"
	}
	var n int
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE user_id = $1 AND created_at > now() - $2::interval`, table),
		userID, window.String()).Scan(&n)
	return n, err
}

// ---- reports ---------------------------------------------------------------

// CreateReport flags a visible post or comment. Reporting twice is a no-op.
func (s *Store) CreateReport(ctx context.Context, reporterID, target, id, reason string) error {
	table := "posts"
	if target == "comment" {
		table = "comments"
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE id = $1 AND status = 'visible')`, table), id).
		Scan(&exists); err != nil {
		return notFoundIfMissing(err)
	}
	if !exists {
		return ErrNotFound
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO reports (target_type, target_id, reporter_id, reason) VALUES ($1, $2, $3, $4)
		ON CONFLICT (target_type, target_id, reporter_id) DO NOTHING`, target, id, reporterID, reason)
	return err
}

// ReportedItem groups the reports about one post or comment for moderators.
type ReportedItem struct {
	TargetType  string    `json:"targetType"`
	TargetID    string    `json:"targetId"`
	PostID      string    `json:"postId"` // the post itself, or the comment's post
	Body        string    `json:"body"`
	Status      string    `json:"status"`
	Author      Author    `json:"author"`
	AuthorID    string    `json:"authorId"`
	Reports     int       `json:"reports"`
	Reasons     []string  `json:"reasons"`
	FirstReport time.Time `json:"firstReport"`
	LastReport  time.Time `json:"lastReport"`
}

// ListReported returns items with reports in the given status (default open), most reported first.
func (s *Store) ListReported(ctx context.Context, status string) ([]ReportedItem, error) {
	if status == "" {
		status = "open"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT r.target_type, r.target_id::text,
		       coalesce(p.id, c.post_id)::text, coalesce(p.body, c.body), coalesce(p.status, c.status),
		       u.id::text, coalesce(u.username, ''), u.display_name, coalesce(u.avatar_version, ''),
		       count(*)::int, array_remove(array_agg(DISTINCT nullif(r.reason, '')), NULL),
		       min(r.created_at), max(r.created_at)
		FROM reports r
		LEFT JOIN posts p ON r.target_type = 'post' AND p.id = r.target_id
		LEFT JOIN comments c ON r.target_type = 'comment' AND c.id = r.target_id
		JOIN users u ON u.id = coalesce(p.user_id, c.user_id)
		WHERE r.status = $1
		GROUP BY 1, 2, 3, 4, 5, 6, 7, 8, 9
		ORDER BY count(*) DESC, max(r.created_at) DESC
		LIMIT 200`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReportedItem{}
	for rows.Next() {
		var it ReportedItem
		if err := rows.Scan(&it.TargetType, &it.TargetID, &it.PostID, &it.Body, &it.Status,
			&it.AuthorID, &it.Author.Username, &it.Author.DisplayName, &it.Author.AvatarVersion,
			&it.Reports, &it.Reasons, &it.FirstReport, &it.LastReport); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ResolveReports closes every open report on a target ("actioned" or "dismissed").
func (s *Store) ResolveReports(ctx context.Context, target, id, resolution string) error {
	_, err := s.pool.Exec(ctx, `UPDATE reports SET status = $3, resolved_at = now()
		WHERE target_type = $1 AND target_id = $2 AND status = 'open'`, target, id, resolution)
	return notFoundIfMissing(err)
}

// CommunityStats are the moderation counts for the admin dashboard.
type CommunityStats struct {
	Profiles    int `json:"profiles"`
	PostsToday  int `json:"postsToday"`
	OpenReports int `json:"openReports"`
}

func (s *Store) CommunityStats(ctx context.Context) (*CommunityStats, error) {
	var st CommunityStats
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM users WHERE username IS NOT NULL)::int,
		(SELECT count(*) FROM posts WHERE status = 'visible' AND created_at > now() - interval '24 hours')::int,
		(SELECT count(DISTINCT (target_type, target_id)) FROM reports WHERE status = 'open')::int`).
		Scan(&st.Profiles, &st.PostsToday, &st.OpenReports)
	return &st, err
}

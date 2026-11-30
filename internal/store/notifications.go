package store

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Notification is one item in a reader's community activity.
type Notification struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"` // like_post | like_comment | comment | reply | mention
	PostID    string     `json:"postId"`
	CommentID *string    `json:"commentId"`
	Snippet   string     `json:"snippet"` // start of the comment or post it is about
	Actor     Author     `json:"actor"`
	ReadAt    *time.Time `json:"readAt"`
	CreatedAt time.Time  `json:"createdAt"`
}

var mentionRE = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_@])@([a-zA-Z0-9_]{3,20})\b`)

// Mentions returns the distinct lower-cased usernames @mentioned in text.
func Mentions(text string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range mentionRE.FindAllStringSubmatch(text, -1) {
		u := strings.ToLower(m[1])
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// notify inserts notifications for recipients, skipping the actor and
// suspended or deleted users. Duplicate likes are ignored.
func notify(ctx context.Context, q querier, kind, actorID, postID string, commentID *string, recipients []string) error {
	for _, to := range recipients {
		if to == "" || to == actorID {
			continue
		}
		if _, err := q.Exec(ctx, `INSERT INTO notifications (user_id, actor_id, kind, post_id, comment_id)
			SELECT id, $2, $3, $4, $5 FROM users WHERE id = $1 AND suspended_at IS NULL
			ON CONFLICT DO NOTHING`, to, actorID, kind, postID, commentID); err != nil {
			return err
		}
	}
	return nil
}

// notifyMentions notifies readers @mentioned in text (who have a profile).
func notifyMentions(ctx context.Context, q querier, text, actorID, postID string, commentID *string) error {
	names := Mentions(text)
	if len(names) == 0 {
		return nil
	}
	rows, err := q.Query(ctx, `SELECT id::text FROM users WHERE lower(username) = ANY($1)`, names)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	return notify(ctx, q, "mention", actorID, postID, commentID, ids)
}

// ListNotifications returns the newest notifications for a reader.
func (s *Store) ListNotifications(ctx context.Context, userID string, limit int) ([]Notification, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT n.id, n.kind, n.post_id, n.comment_id,
		       left(coalesce(c.body, p.body), 140),
		       a.id, coalesce(a.username, ''), a.display_name, coalesce(a.avatar_version, ''),
		       n.read_at, n.created_at
		FROM notifications n
		JOIN users a ON a.id = n.actor_id
		JOIN posts p ON p.id = n.post_id AND p.status = 'visible'
		LEFT JOIN comments c ON c.id = n.comment_id
		WHERE n.user_id = $1 AND (n.comment_id IS NULL OR c.status = 'visible')
		ORDER BY n.created_at DESC LIMIT $2`, userID, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Notification{}
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.Kind, &n.PostID, &n.CommentID, &n.Snippet,
			&n.Actor.ID, &n.Actor.Username, &n.Actor.DisplayName, &n.Actor.AvatarVersion,
			&n.ReadAt, &n.CreatedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	unread, err := s.UnreadNotifications(ctx, userID)
	return out, unread, err
}

func (s *Store) UnreadNotifications(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM notifications n JOIN posts p ON p.id = n.post_id AND p.status = 'visible'
		WHERE n.user_id = $1 AND n.read_at IS NULL`, userID).Scan(&n)
	return n, err
}

func (s *Store) MarkNotificationsRead(ctx context.Context, userID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE notifications SET read_at = now() WHERE user_id = $1 AND read_at IS NULL`, userID)
	return err
}

// ProfileStats are shown on a public profile.
type ProfileStats struct {
	Posts         int `json:"posts"`
	Comments      int `json:"comments"`
	LikesReceived int `json:"likesReceived"`
}

func (s *Store) ProfileStats(ctx context.Context, userID string) (*ProfileStats, error) {
	var st ProfileStats
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM posts WHERE user_id = $1 AND status = 'visible')::int,
		(SELECT count(*) FROM comments WHERE user_id = $1 AND status = 'visible')::int,
		(SELECT coalesce(sum(like_count), 0) FROM posts WHERE user_id = $1 AND status = 'visible')::int +
		(SELECT coalesce(sum(like_count), 0) FROM comments WHERE user_id = $1 AND status = 'visible')::int`, userID).
		Scan(&st.Posts, &st.Comments, &st.LikesReceived)
	return &st, err
}

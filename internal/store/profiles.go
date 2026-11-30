package store

import (
	"context"
	"fmt"
	"strings"
)

// ProfileUpdate changes a reader's public profile. Nil fields are left as they are.
type ProfileUpdate struct {
	Username    *string `json:"username"`
	DisplayName *string `json:"displayName"`
	Bio         *string `json:"bio"`
}

// UpdateProfile saves the profile; ErrConflict means the username is taken.
func (s *Store) UpdateProfile(ctx context.Context, id string, in ProfileUpdate) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `
		WITH u AS (
			UPDATE users SET username = coalesce($2, username), display_name = coalesce($3, display_name),
			                 bio = coalesce($4, bio)
			WHERE id = $1 RETURNING *)
		SELECT `+userCols+` FROM u`, id, in.Username, in.DisplayName, in.Bio))
	if err != nil && isUniqueViolation(err) {
		return nil, ErrConflict
	}
	return u, err
}

// UsernameTaken reports whether another user already has name (any letter case).
func (s *Store) UsernameTaken(ctx context.Context, name, exceptUserID string) (bool, error) {
	var taken bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE lower(username) = lower($1) AND id::text <> $2)`,
		name, exceptUserID).Scan(&taken)
	return taken, err
}

// SetAvatar stores the new picture's key and returns the previous key (to delete), if any.
func (s *Store) SetAvatar(ctx context.Context, id string, key, version *string) (old *string, err error) {
	err = s.pool.QueryRow(ctx, `
		UPDATE users u SET avatar_key = $2, avatar_version = $3
		FROM (SELECT avatar_key FROM users WHERE id = $1 FOR UPDATE) prev
		WHERE u.id = $1 RETURNING prev.avatar_key`, id, key, version).Scan(&old)
	return old, notFoundIfMissing(err)
}

func (s *Store) SetSuspended(ctx context.Context, id string, suspended bool) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `
		WITH u AS (UPDATE users SET suspended_at = CASE WHEN $2 THEN coalesce(suspended_at, now()) END
		           WHERE id = $1 RETURNING *)
		SELECT `+userCols+` FROM u`, id, suspended))
}

// AdminUserRow is one line of the admin users list.
type AdminUserRow struct {
	User
	Posts    int `json:"posts"`
	Comments int `json:"comments"`
	Reports  int `json:"reports"` // open reports against their content
}

func (s *Store) ListUsers(ctx context.Context, q string, page, pageSize int) ([]AdminUserRow, int, error) {
	where, args := "", []any{}
	if q = strings.TrimSpace(q); q != "" {
		args = append(args, "%"+escapeLike(q)+"%")
		where = ` WHERE u.username ILIKE $1 OR u.email ILIKE $1 OR u.phone ILIKE $1 OR u.display_name ILIKE $1`
	}
	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM users u`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 25
	}
	if page < 1 {
		page = 1
	}
	args = append(args, pageSize, (page-1)*pageSize)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT `+userCols+`,
		(SELECT count(*) FROM posts p WHERE p.user_id = u.id AND p.status <> 'deleted')::int,
		(SELECT count(*) FROM comments c WHERE c.user_id = u.id AND c.status <> 'deleted')::int,
		(SELECT count(*) FROM reports r
		  LEFT JOIN posts rp ON r.target_type = 'post' AND rp.id = r.target_id
		  LEFT JOIN comments rc ON r.target_type = 'comment' AND rc.id = r.target_id
		  WHERE r.status = 'open' AND coalesce(rp.user_id, rc.user_id) = u.id)::int
		FROM users u%s ORDER BY u.created_at DESC LIMIT $%d OFFSET $%d`, where, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []AdminUserRow{}
	for rows.Next() {
		var r AdminUserRow
		u := &r.User
		if err := rows.Scan(&u.ID, &u.Phone, &u.Email, &u.GoogleLinked, &u.HasPassword, &u.Username, &u.DisplayName, &u.Bio,
			&u.AvatarKey, &u.AvatarVersion, &u.SuspendedAt, &u.CreatedAt, &u.LastLoginAt,
			&r.Posts, &r.Comments, &r.Reports); err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

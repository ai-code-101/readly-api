package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type User struct {
	ID            string     `json:"id"`
	Phone         *string    `json:"phone"` // from the mobile network (subscribers)
	Email         *string    `json:"email"` // from Google sign-in
	GoogleLinked  bool       `json:"googleLinked"`
	HasPassword   bool       `json:"hasPassword"` // can sign in with email + password
	Username      *string    `json:"username"`    // nil until the reader sets up a profile
	DisplayName   string     `json:"displayName"`
	Bio           string     `json:"bio"`
	AvatarKey     *string    `json:"-"`
	AvatarVersion string     `json:"-"`
	SuspendedAt   *time.Time `json:"suspendedAt"`
	CreatedAt     time.Time  `json:"createdAt"`
	LastLoginAt   *time.Time `json:"lastLoginAt"`
}

const userCols = `u.id, u.phone, u.email, u.google_sub IS NOT NULL, u.password_hash IS NOT NULL, u.username, u.display_name, u.bio,
	u.avatar_key, coalesce(u.avatar_version, ''), u.suspended_at, u.created_at, u.last_login_at`

func scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Phone, &u.Email, &u.GoogleLinked, &u.HasPassword, &u.Username, &u.DisplayName, &u.Bio,
		&u.AvatarKey, &u.AvatarVersion, &u.SuspendedAt, &u.CreatedAt, &u.LastLoginAt)
	if err != nil {
		return nil, notFoundIfMissing(err)
	}
	return &u, nil
}

type Subscription struct {
	ID        string    `json:"id"`
	UserID    string    `json:"userId"`
	Plan      string    `json:"plan"`
	AmountKES int       `json:"amountKes"`
	Source    string    `json:"source"`
	StartsAt  time.Time `json:"startsAt"`
	EndsAt    time.Time `json:"endsAt"`
	CreatedAt time.Time `json:"createdAt"`
}

// ---- users & sessions -------------------------------------------------------------

// UpsertUser returns the user for phone, creating it on first login, and stamps last_login_at.
func (s *Store) UpsertUser(ctx context.Context, phone string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `
		WITH u AS (
			INSERT INTO users (phone, last_login_at) VALUES ($1, now())
			ON CONFLICT (phone) DO UPDATE SET last_login_at = now()
			RETURNING *)
		SELECT `+userCols+` FROM u`, phone))
}

// GoogleIdentity is what a verified Google ID token tells us about the reader.
type GoogleIdentity struct {
	Subject string
	Email   string
	Name    string
}

// SignInWithGoogle returns the user for a Google account, creating it on first
// sign-in. If linkTo is a signed-in user without a Google account (e.g. a
// subscriber known by phone number), the Google account is attached to them.
func (s *Store) SignInWithGoogle(ctx context.Context, g GoogleIdentity, linkTo string) (*User, error) {
	var out *User
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var existing string
		err := tx.QueryRow(ctx, `SELECT id FROM users WHERE google_sub = $1`, g.Subject).Scan(&existing)
		switch {
		case err == nil:
			// Known Google account.
		case errors.Is(err, pgx.ErrNoRows) && linkTo == "" && g.Email != "":
			// Same verified email as an email+password account: that is this reader.
			err := tx.QueryRow(ctx, `UPDATE users SET google_sub = $2 WHERE lower(email) = lower($1) AND google_sub IS NULL RETURNING id`,
				g.Email, g.Subject).Scan(&existing)
			if err == nil {
				break
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO users (google_sub, email, display_name) VALUES ($1, $2, $3) RETURNING id`,
				g.Subject, g.Email, truncate(g.Name, 50)).Scan(&existing); err != nil {
				return err
			}
		case errors.Is(err, pgx.ErrNoRows) && linkTo != "":
			tag, err := tx.Exec(ctx, `UPDATE users SET google_sub = $2, email = $3 WHERE id = $1 AND google_sub IS NULL`,
				linkTo, g.Subject, g.Email)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 1 {
				existing = linkTo
				break
			}
			fallthrough
		case errors.Is(err, pgx.ErrNoRows):
			if err := tx.QueryRow(ctx, `INSERT INTO users (google_sub, email, display_name) VALUES ($1, $2, $3) RETURNING id`,
				g.Subject, g.Email, truncate(g.Name, 50)).Scan(&existing); err != nil {
				return err
			}
		default:
			return err
		}
		u, err := scanUser(tx.QueryRow(ctx, `
			WITH u AS (UPDATE users SET last_login_at = now(), email = coalesce(nullif($2, ''), email) WHERE id = $1 RETURNING *)
			SELECT `+userCols+` FROM u`, existing, g.Email))
		out = u
		return err
	})
	return out, err
}

var ErrEmailTaken = errors.New("email already registered")

// CreatePasswordUser creates an email + password account with its username.
// It returns ErrEmailTaken or ErrConflict (username taken).
func (s *Store) CreatePasswordUser(ctx context.Context, email, passwordHash, username, displayName string) (*User, error) {
	u, err := scanUser(s.pool.QueryRow(ctx, `
		WITH u AS (
			INSERT INTO users (email, password_hash, username, display_name, last_login_at)
			VALUES ($1, $2, $3, $4, now()) RETURNING *)
		SELECT `+userCols+` FROM u`, email, passwordHash, username, displayName))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		if pgErr.ConstraintName == "users_email_idx" {
			return nil, ErrEmailTaken
		}
		return nil, ErrConflict
	}
	return u, err
}

// PasswordLogin returns the user and stored hash for an email, or ErrNotFound.
// hash is "" for accounts that only use Google.
func (s *Store) PasswordLogin(ctx context.Context, email string) (*User, string, error) {
	var hash *string
	u, err := scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users u WHERE lower(u.email) = lower($1)`, email))
	if err != nil {
		return nil, "", err
	}
	if err := s.pool.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1`, u.ID).Scan(&hash); err != nil {
		return nil, "", err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE users SET last_login_at = now() WHERE id = $1`, u.ID)
	if hash == nil {
		return u, "", nil
	}
	return u, *hash, nil
}

func (s *Store) PasswordHash(ctx context.Context, id string) (string, error) {
	var hash *string
	err := s.pool.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1`, id).Scan(&hash)
	if err != nil {
		return "", notFoundIfMissing(err)
	}
	if hash == nil {
		return "", nil
	}
	return *hash, nil
}

// SetPassword sets (or changes) the user's password; email must be set for the account.
func (s *Store) SetPassword(ctx context.Context, id, hash string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1 AND email IS NOT NULL`, id, hash)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users u WHERE u.id = $1`, id))
}

func (s *Store) UserByUsername(ctx context.Context, username string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM users u WHERE lower(u.username) = lower($1)`, username))
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func (s *Store) CreateSession(ctx context.Context, userID, tokenHash string, ttl time.Duration) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (user_id, token_hash, expires_at) VALUES ($1, $2, now() + $3::interval)`,
		userID, tokenHash, ttl.String())
	return err
}

// UserBySession resolves a session token hash to its user and refreshes last_seen_at.
func (s *Store) UserBySession(ctx context.Context, tokenHash string) (*User, error) {
	return scanUser(s.pool.QueryRow(ctx, `
		UPDATE sessions SET last_seen_at = now()
		FROM users u
		WHERE sessions.token_hash = $1 AND sessions.expires_at > now() AND u.id = sessions.user_id
		RETURNING `+userCols, tokenHash))
}

func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// ---- subscriptions ----------------------------------------------------------------

const subscriptionCols = `id, user_id, plan, amount_kes, source, starts_at, ends_at, created_at`

func scanSubscription(row pgx.Row) (*Subscription, error) {
	var x Subscription
	err := row.Scan(&x.ID, &x.UserID, &x.Plan, &x.AmountKES, &x.Source, &x.StartsAt, &x.EndsAt, &x.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &x, err
}

// ActiveSubscription returns the subscription covering now, if any.
func (s *Store) ActiveSubscription(ctx context.Context, userID string) (*Subscription, error) {
	return scanSubscription(s.pool.QueryRow(ctx, `SELECT `+subscriptionCols+` FROM subscriptions
		WHERE user_id = $1 AND starts_at <= now() AND ends_at > now() ORDER BY ends_at DESC LIMIT 1`, userID))
}

// AddSubscription grants a new period of length d. Renewing early stacks the new
// period after the current one, so already-paid time is never lost.
func (s *Store) AddSubscription(ctx context.Context, userID, plan string, amountKES int, source string, d time.Duration) (*Subscription, error) {
	return scanSubscription(s.pool.QueryRow(ctx, `
		WITH start AS (
			SELECT greatest(now(), coalesce((SELECT max(ends_at) FROM subscriptions WHERE user_id = $1), now())) AS t
		)
		INSERT INTO subscriptions (user_id, plan, amount_kes, source, starts_at, ends_at)
		SELECT $1, $2, $3, $4, t, t + $5::interval FROM start
		RETURNING `+subscriptionCols, userID, plan, amountKES, source, d.String()))
}

// SubscriberRow is one line of the admin "subscribers" list.
type SubscriberRow struct {
	UserID             string     `json:"userId"`
	Phone              *string    `json:"phone"`
	JoinedAt           time.Time  `json:"joinedAt"`
	LastLoginAt        *time.Time `json:"lastLoginAt"`
	PeriodStartsAt     time.Time  `json:"periodStartsAt"`
	PeriodEndsAt       time.Time  `json:"periodEndsAt"`
	ActiveNow          bool       `json:"activeNow"`
	TotalSubscriptions int        `json:"totalSubscriptions"`
	BooksInProgress    int        `json:"booksInProgress"`
}

// SubscribersOn lists users whose subscription overlapped the given Nairobi calendar day.
func (s *Store) SubscribersOn(ctx context.Context, day string) ([]SubscriberRow, error) {
	rows, err := s.pool.Query(ctx, `
		WITH bounds AS (
			SELECT ($1::date)::timestamp AT TIME ZONE 'Africa/Nairobi' AS d0,
			       ($1::date + 1)::timestamp AT TIME ZONE 'Africa/Nairobi' AS d1
		), periods AS (
			SELECT DISTINCT ON (x.user_id) x.user_id, x.starts_at, x.ends_at
			FROM subscriptions x, bounds
			WHERE x.starts_at < bounds.d1 AND x.ends_at > bounds.d0
			ORDER BY x.user_id, x.ends_at DESC
		)
		SELECT u.id, u.phone, u.created_at, u.last_login_at, p.starts_at, p.ends_at,
		       EXISTS (SELECT 1 FROM subscriptions a WHERE a.user_id = u.id AND a.starts_at <= now() AND a.ends_at > now()),
		       (SELECT count(*) FROM subscriptions c WHERE c.user_id = u.id)::int,
		       (SELECT count(*) FROM reading_progress r WHERE r.user_id = u.id)::int
		FROM periods p JOIN users u ON u.id = p.user_id
		ORDER BY p.starts_at DESC`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SubscriberRow{}
	for rows.Next() {
		var r SubscriberRow
		if err := rows.Scan(&r.UserID, &r.Phone, &r.JoinedAt, &r.LastLoginAt, &r.PeriodStartsAt, &r.PeriodEndsAt,
			&r.ActiveNow, &r.TotalSubscriptions, &r.BooksInProgress); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---- reading progress -------------------------------------------------------------

type Progress struct {
	BookSlug  string    `json:"slug"`
	Title     string    `json:"title"`
	Author    string    `json:"author"`
	CFI       string    `json:"cfi"`
	Percent   float64   `json:"percent"`
	Chapter   string    `json:"chapter"`
	UpdatedAt time.Time `json:"updatedAt"`
	CoverVer  string    `json:"-"`
}

const progressSelect = `
SELECT b.slug, b.title, b.author, p.cfi, p.percent::float8, p.chapter, p.updated_at, coalesce(left(f.sha256, 12), '')
FROM reading_progress p
JOIN books b ON b.id = p.book_id
LEFT JOIN files f ON f.id = b.cover_file_id`

func collectProgress(rows pgx.Rows) ([]Progress, error) {
	defer rows.Close()
	out := []Progress{}
	for rows.Next() {
		var p Progress
		if err := rows.Scan(&p.BookSlug, &p.Title, &p.Author, &p.CFI, &p.Percent, &p.Chapter, &p.UpdatedAt, &p.CoverVer); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) ListProgress(ctx context.Context, userID string) ([]Progress, error) {
	rows, err := s.pool.Query(ctx, progressSelect+` WHERE p.user_id = $1 AND b.status = 'published' ORDER BY p.updated_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	return collectProgress(rows)
}

func (s *Store) GetProgress(ctx context.Context, userID, slug string) (*Progress, error) {
	rows, err := s.pool.Query(ctx, progressSelect+` WHERE p.user_id = $1 AND b.slug = $2`, userID, slug)
	if err != nil {
		return nil, err
	}
	ps, err := collectProgress(rows)
	if err != nil {
		return nil, err
	}
	if len(ps) == 0 {
		return nil, ErrNotFound
	}
	return &ps[0], nil
}

// SaveProgress upserts the reader's position; older writes (by client timestamp) never overwrite newer ones.
func (s *Store) SaveProgress(ctx context.Context, userID, slug, cfi string, percent float64, chapter string, at time.Time) error {
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO reading_progress (user_id, book_id, cfi, percent, chapter, updated_at)
		SELECT $1, b.id, $3, $4, $5, $6 FROM books b WHERE b.slug = $2
		ON CONFLICT (user_id, book_id) DO UPDATE
		SET cfi = EXCLUDED.cfi, percent = EXCLUDED.percent, chapter = EXCLUDED.chapter, updated_at = EXCLUDED.updated_at
		WHERE reading_progress.updated_at <= EXCLUDED.updated_at`,
		userID, slug, cfi, percent, chapter, at)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// Either the book doesn't exist or a newer position is already stored.
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM books WHERE slug = $1)`, slug).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

// SubscriptionStats are the subscriber numbers on the admin dashboard.
type SubscriptionStats struct {
	ActiveSubscribers  int `json:"activeSubscribers"`
	SubscriptionsToday int `json:"subscriptionsToday"`
	Users              int `json:"users"`
}

func (s *Store) SubscriptionStats(ctx context.Context) (*SubscriptionStats, error) {
	var st SubscriptionStats
	err := s.pool.QueryRow(ctx, `
		SELECT (SELECT count(DISTINCT user_id) FROM subscriptions WHERE starts_at <= now() AND ends_at > now())::int,
		       (SELECT count(*) FROM subscriptions
		         WHERE (created_at AT TIME ZONE 'Africa/Nairobi')::date = `+nairobiToday+`)::int,
		       (SELECT count(*) FROM users)::int`).Scan(&st.ActiveSubscribers, &st.SubscriptionsToday, &st.Users)
	return &st, err
}

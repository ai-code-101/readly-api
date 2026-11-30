-- Audiobook chapters. The audio itself lives in blob storage (local dir or
-- Cloud Storage) under storage_key; a track is "pending" until its upload is
-- confirmed.
CREATE TABLE audio_tracks (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    book_id           uuid        NOT NULL REFERENCES books(id) ON DELETE CASCADE,
    position          int         NOT NULL DEFAULT 0,
    title             text        NOT NULL,
    storage_key       text        NOT NULL UNIQUE,
    mime_type         text        NOT NULL,
    size_bytes        bigint      NOT NULL DEFAULT 0,
    duration_seconds  int         NOT NULL DEFAULT 0 CHECK (duration_seconds >= 0),
    status            text        NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'ready')),
    created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audio_tracks_book_idx ON audio_tracks (book_id, position);

-- Readers can now also sign in with Google. A subscriber identified by phone
-- number and a Google account are the same user once linked.
ALTER TABLE users ALTER COLUMN phone DROP NOT NULL;
ALTER TABLE users
    ADD COLUMN google_sub      text UNIQUE,
    ADD COLUMN email           text,
    ADD COLUMN username        text,
    ADD COLUMN display_name    text NOT NULL DEFAULT '',
    ADD COLUMN bio             text NOT NULL DEFAULT '',
    ADD COLUMN avatar_key      text,
    ADD COLUMN avatar_version  text,
    ADD COLUMN suspended_at    timestamptz;
-- Usernames are unique regardless of letter case.
CREATE UNIQUE INDEX users_username_idx ON users (lower(username));

-- Community: posts (optionally about a book), comments, likes and reports.
CREATE TABLE posts (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    book_id        uuid        REFERENCES books(id) ON DELETE CASCADE,
    body           text        NOT NULL CHECK (length(body) BETWEEN 1 AND 5000),
    spoiler        boolean     NOT NULL DEFAULT false,
    status         text        NOT NULL DEFAULT 'visible' CHECK (status IN ('visible', 'hidden', 'deleted')),
    like_count     int         NOT NULL DEFAULT 0,
    comment_count  int         NOT NULL DEFAULT 0,
    edited_at      timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX posts_feed_idx ON posts (created_at DESC) WHERE status = 'visible';
CREATE INDEX posts_book_idx ON posts (book_id, created_at DESC) WHERE status = 'visible';
CREATE INDEX posts_user_idx ON posts (user_id, created_at DESC);

CREATE TABLE comments (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    post_id     uuid        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    body        text        NOT NULL CHECK (length(body) BETWEEN 1 AND 2000),
    status      text        NOT NULL DEFAULT 'visible' CHECK (status IN ('visible', 'hidden', 'deleted')),
    like_count  int         NOT NULL DEFAULT 0,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX comments_post_idx ON comments (post_id, created_at);
CREATE INDEX comments_user_idx ON comments (user_id, created_at DESC);

CREATE TABLE post_likes (
    post_id     uuid        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (post_id, user_id)
);

CREATE TABLE comment_likes (
    comment_id  uuid        NOT NULL REFERENCES comments(id) ON DELETE CASCADE,
    user_id     uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (comment_id, user_id)
);

CREATE TABLE reports (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    target_type  text        NOT NULL CHECK (target_type IN ('post', 'comment')),
    target_id    uuid        NOT NULL,
    reporter_id  uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    reason       text        NOT NULL DEFAULT '',
    status       text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'actioned', 'dismissed')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    resolved_at  timestamptz,
    UNIQUE (target_type, target_id, reporter_id)
);
CREATE INDEX reports_open_idx ON reports (created_at) WHERE status = 'open';

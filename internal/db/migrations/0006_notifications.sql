-- Community notifications: likes, comments, replies and @mentions.
CREATE TABLE notifications (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,  -- who is notified
    actor_id    uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,  -- who did it
    kind        text        NOT NULL CHECK (kind IN ('like_post', 'like_comment', 'comment', 'reply', 'mention')),
    post_id     uuid        NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    comment_id  uuid        REFERENCES comments(id) ON DELETE CASCADE,
    read_at     timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX notifications_user_idx ON notifications (user_id, created_at DESC);
CREATE INDEX notifications_unread_idx ON notifications (user_id) WHERE read_at IS NULL;
-- A like notifies once, even if it is removed and added again.
CREATE UNIQUE INDEX notifications_like_once ON notifications (user_id, actor_id, kind, post_id, coalesce(comment_id, post_id))
    WHERE kind IN ('like_post', 'like_comment');

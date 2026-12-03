CREATE TABLE calls_camera_viewing_clock (
    viewing_id text PRIMARY KEY,
    next_turn_at timestamptz NOT NULL,
    last_served_at timestamptz,
    served_count bigint NOT NULL DEFAULT 0 CHECK (served_count >= 0)
);

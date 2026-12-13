-- +goose Up
-- How far each member got through the web app's onboarding tours. Private,
-- owner-only UI state; no row means the tour was never started.
CREATE TABLE user_tours (
 user_id text NOT NULL,
 tour_id text NOT NULL CHECK (tour_id ~ '^[a-z][a-z0-9_-]{0,31}$'),
 status text NOT NULL CHECK (status IN ('in_progress','completed','dismissed')),
 step_id text CHECK (char_length(step_id) BETWEEN 1 AND 64),
 version integer NOT NULL CHECK (version BETWEEN 1 AND 1000),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (user_id, tour_id)
);

-- +goose Down
DROP TABLE user_tours;

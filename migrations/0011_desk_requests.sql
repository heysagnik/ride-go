-- Requests from the web admin's complaints desk. The web writes a row and queues a job; the
-- delivery server carries it out and writes the result back, so the two share no secret.
CREATE TABLE IF NOT EXISTS desk_requests (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ref text NOT NULL,
    action varchar(20) NOT NULL,
    body jsonb NOT NULL DEFAULT '{}'::jsonb,
    status varchar(10) NOT NULL DEFAULT 'pending',
    http_status integer,
    result jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    CHECK (action IN ('show', 'request-info', 'propose', 'resolve')),
    CHECK (status IN ('pending', 'done'))
);
CREATE INDEX IF NOT EXISTS idx_desk_requests_old ON desk_requests (created_at);

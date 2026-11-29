CREATE TABLE IF NOT EXISTS igm_issues (
    bap_id text NOT NULL,
    issue_id text NOT NULL,
    bap_uri text NOT NULL,
    transaction_id text NOT NULL,
    order_id uuid REFERENCES logistics_orders (id),
    category text NOT NULL DEFAULT '',
    status varchar(20) NOT NULL,
    level varchar(20) NOT NULL,
    document jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (bap_id, issue_id)
);
CREATE INDEX IF NOT EXISTS idx_igm_issues_open ON igm_issues (status, created_at) WHERE status <> 'CLOSED';

-- The action trail is append only.
CREATE TABLE IF NOT EXISTS igm_actions (
    seq bigserial PRIMARY KEY,
    bap_id text NOT NULL,
    issue_id text NOT NULL,
    action_id text NOT NULL,
    action jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (bap_id, issue_id, action_id),
    FOREIGN KEY (bap_id, issue_id) REFERENCES igm_issues (bap_id, issue_id) ON DELETE CASCADE
);

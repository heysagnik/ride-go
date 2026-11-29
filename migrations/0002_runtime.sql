CREATE TABLE IF NOT EXISTS jobs (
    id bigserial PRIMARY KEY,
    kind text NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}'::jsonb,
    status text NOT NULL DEFAULT 'pending',
    run_at timestamptz NOT NULL DEFAULT now(),
    attempts integer NOT NULL DEFAULT 0,
    max_attempts integer NOT NULL DEFAULT 5,
    locked_at timestamptz,
    finished_at timestamptz,
    last_error text,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_jobs_due ON jobs (run_at) WHERE status IN ('pending', 'running');
CREATE INDEX IF NOT EXISTS idx_jobs_finished ON jobs (finished_at) WHERE finished_at IS NOT NULL;

ALTER TABLE rides ADD COLUMN IF NOT EXISTS final_fare numeric(10, 2);

CREATE TABLE IF NOT EXISTS ride_payments (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id uuid NOT NULL UNIQUE REFERENCES rides (id) ON DELETE CASCADE,
    method varchar(20) NOT NULL,
    amount numeric(10, 2) NOT NULL,
    status varchar(20) NOT NULL DEFAULT 'due',
    collected_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS ride_status_log (
    id bigserial PRIMARY KEY,
    ride_id uuid NOT NULL REFERENCES rides (id) ON DELETE CASCADE,
    from_status varchar(30),
    to_status varchar(30) NOT NULL,
    actor varchar(128),
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ride_status_log_ride ON ride_status_log (ride_id, created_at);

CREATE TABLE IF NOT EXISTS ondc_transactions (
    transaction_id text NOT NULL,
    bap_id text NOT NULL,
    bap_uri text NOT NULL,
    domain text NOT NULL,
    version text NOT NULL,
    city text,
    state text NOT NULL DEFAULT 'searched',
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (transaction_id, bap_id)
);

CREATE TABLE IF NOT EXISTS ondc_messages (
    id bigserial PRIMARY KEY,
    transaction_id text NOT NULL,
    message_id text NOT NULL,
    bap_id text NOT NULL,
    direction text NOT NULL,
    action text NOT NULL,
    payload jsonb NOT NULL,
    signature_valid boolean,
    http_status integer,
    response jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_ondc_inbound_message ON ondc_messages (bap_id, message_id, action) WHERE direction = 'in';
CREATE INDEX IF NOT EXISTS idx_ondc_messages_txn ON ondc_messages (transaction_id, created_at);

CREATE TABLE IF NOT EXISTS ondc_ride_links (
    ride_id uuid PRIMARY KEY REFERENCES rides (id) ON DELETE CASCADE,
    transaction_id text NOT NULL,
    bap_id text NOT NULL,
    bap_uri text NOT NULL,
    ondc_order_id text NOT NULL UNIQUE,
    fulfillment_id text NOT NULL,
    item_id text NOT NULL,
    quote jsonb,
    buyer jsonb,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ondc_ride_links_txn ON ondc_ride_links (transaction_id, bap_id);

CREATE TABLE IF NOT EXISTS ondc_quotes (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    transaction_id text NOT NULL,
    bap_id text NOT NULL,
    item_id text NOT NULL,
    ride_type varchar(20) NOT NULL,
    pickup_lat numeric(10, 7) NOT NULL,
    pickup_lng numeric(10, 7) NOT NULL,
    drop_lat numeric(10, 7) NOT NULL,
    drop_lng numeric(10, 7) NOT NULL,
    pickup_address text,
    drop_address text,
    fare numeric(10, 2) NOT NULL,
    breakdown jsonb NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ondc_quotes_txn ON ondc_quotes (transaction_id, bap_id);

CREATE TABLE IF NOT EXISTS logistics_quotes (
    bap_id text NOT NULL,
    transaction_id text NOT NULL,
    pickup_lat numeric(10, 7) NOT NULL,
    pickup_lng numeric(10, 7) NOT NULL,
    drop_lat numeric(10, 7) NOT NULL,
    drop_lng numeric(10, 7) NOT NULL,
    distance_km numeric(6, 2) NOT NULL,
    fee numeric(10, 2) NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (bap_id, transaction_id)
);

CREATE TABLE IF NOT EXISTS logistics_orders (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    bap_id text NOT NULL,
    bap_uri text NOT NULL,
    order_id text NOT NULL,
    transaction_id text NOT NULL,
    city text NOT NULL,
    state varchar(30) NOT NULL DEFAULT 'Searching-for-Agent',
    driver_id uuid REFERENCES driver_profiles (id),
    fee numeric(10, 2) NOT NULL,
    distance_km numeric(6, 2) NOT NULL,
    pickup_lat numeric(10, 7) NOT NULL,
    pickup_lng numeric(10, 7) NOT NULL,
    drop_lat numeric(10, 7) NOT NULL,
    drop_lng numeric(10, 7) NOT NULL,
    pickup_code text NOT NULL DEFAULT '',
    drop_code text NOT NULL DEFAULT '',
    ready boolean NOT NULL DEFAULT false,
    returning_goods boolean NOT NULL DEFAULT false,
    cancelled_by text,
    cancel_reason text,
    cancel_charge numeric(10, 2),
    return_charge numeric(10, 2) NOT NULL DEFAULT 0,
    searching_since timestamptz NOT NULL DEFAULT now(),
    released_by uuid[] NOT NULL DEFAULT '{}',
    track_token text NOT NULL UNIQUE,
    document jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (bap_id, order_id)
);
CREATE INDEX IF NOT EXISTS idx_logistics_orders_open ON logistics_orders (state) WHERE driver_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_logistics_rider_one_open ON logistics_orders (driver_id)
    WHERE state NOT IN ('Order-delivered', 'Cancelled', 'RTO-Delivered');

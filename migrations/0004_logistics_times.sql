ALTER TABLE logistics_orders
    ADD COLUMN IF NOT EXISTS picked_up_at timestamptz,
    ADD COLUMN IF NOT EXISTS delivered_at timestamptz,
    ADD COLUMN IF NOT EXISTS return_started_at timestamptz,
    ADD COLUMN IF NOT EXISTS returned_at timestamptz;

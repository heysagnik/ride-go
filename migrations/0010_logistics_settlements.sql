-- One row per finished delivery order: what the buyer app owes us and what the rider is owed.
-- Amounts are fixed when the order finishes, so a later change of fee settings does not rewrite history.
CREATE TABLE IF NOT EXISTS logistics_settlements (
    order_id uuid PRIMARY KEY REFERENCES logistics_orders (id),
    bap_id text NOT NULL,
    driver_id uuid REFERENCES driver_profiles (id),
    outcome varchar(20) NOT NULL,
    billable numeric(10, 2) NOT NULL,
    platform_fee numeric(10, 2) NOT NULL,
    rider_amount numeric(10, 2) NOT NULL,
    completed_at timestamptz NOT NULL,
    payout_due date NOT NULL,
    payout_status varchar(10) NOT NULL DEFAULT 'pending',
    payout_ref text,
    paid_at timestamptz,
    receivable_status varchar(10) NOT NULL DEFAULT 'expected',
    received_ref text,
    received_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (payout_status IN ('pending', 'paid')),
    CHECK (receivable_status IN ('expected', 'received'))
);
CREATE INDEX IF NOT EXISTS idx_settlements_payout ON logistics_settlements (payout_due) WHERE payout_status = 'pending';
CREATE INDEX IF NOT EXISTS idx_settlements_receivable ON logistics_settlements (bap_id) WHERE receivable_status = 'expected';

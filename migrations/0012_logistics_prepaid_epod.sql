-- Prepaid delivery: a buyer app tops up a wallet with us and orders are paid from it. Buyer apps
-- without a wallet row are not offered payment on order.
CREATE TABLE IF NOT EXISTS logistics_wallets (
    bap_id text PRIMARY KEY,
    balance numeric(12, 2) NOT NULL CHECK (balance >= 0),
    updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE IF NOT EXISTS logistics_wallet_entries (
    order_id uuid NOT NULL REFERENCES logistics_orders (id) ON DELETE CASCADE,
    kind varchar(10) NOT NULL CHECK (kind IN ('debit', 'refund')),
    bap_id text NOT NULL,
    amount numeric(10, 2) NOT NULL CHECK (amount > 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (order_id, kind)
);

-- Proof of delivery: a photo link taken at pickup and at the drop.
ALTER TABLE logistics_orders ADD COLUMN IF NOT EXISTS pickup_proof jsonb;
ALTER TABLE logistics_orders ADD COLUMN IF NOT EXISTS delivery_proof jsonb;

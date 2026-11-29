ALTER TABLE logistics_orders ADD COLUMN IF NOT EXISTS return_to_origin boolean NOT NULL DEFAULT true;

DROP INDEX IF EXISTS uq_logistics_rider_one_open;
CREATE UNIQUE INDEX IF NOT EXISTS uq_logistics_rider_one_open ON logistics_orders (driver_id)
    WHERE state NOT IN ('Order-delivered', 'Cancelled', 'RTO-Delivered', 'RTO-Disposed');

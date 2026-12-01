-- A rider may now carry a second delivery; the limit is enforced when a job is accepted.
DROP INDEX IF EXISTS uq_logistics_rider_one_open;
CREATE INDEX IF NOT EXISTS idx_logistics_rider_open ON logistics_orders (driver_id)
    WHERE state NOT IN ('Order-delivered', 'Cancelled', 'RTO-Delivered', 'RTO-Disposed');

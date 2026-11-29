CREATE TABLE IF NOT EXISTS users (
    id varchar(128) PRIMARY KEY,
    email varchar(255),
    phone varchar(20),
    full_name varchar(255),
    photo_url text,
    role varchar(20) NOT NULL DEFAULT 'customer',
    is_active boolean NOT NULL DEFAULT true,
    last_login_at timestamptz,
    created_at timestamptz DEFAULT now(),
    external_source varchar(50),
    external_id varchar(128)
);
CREATE INDEX IF NOT EXISTS idx_users_role ON users (role);
CREATE UNIQUE INDEX IF NOT EXISTS uq_users_external ON users (external_source, external_id) WHERE external_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS sessions (
    id varchar(128) PRIMARY KEY,
    user_id varchar(128) NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token text NOT NULL UNIQUE,
    expires_at timestamptz NOT NULL,
    created_at timestamptz DEFAULT now(),
    updated_at timestamptz DEFAULT now(),
    ip_address varchar(64),
    user_agent text
);
CREATE INDEX IF NOT EXISTS idx_sessions_token ON sessions (token);
CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions (user_id);

CREATE TABLE IF NOT EXISTS driver_profiles (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id varchar(128) NOT NULL UNIQUE REFERENCES users (id) ON DELETE CASCADE,
    full_name varchar(255) NOT NULL DEFAULT 'Pending',
    license_number varchar(100),
    vehicle_plate_number varchar(20),
    vehicle_type varchar(20),
    bank_account_number varchar(50),
    bank_ifsc varchar(20),
    bank_account_holder_name varchar(255),
    referral_code varchar(12),
    referred_by uuid REFERENCES driver_profiles (id) ON DELETE SET NULL,
    is_verified boolean NOT NULL DEFAULT false,
    is_online boolean NOT NULL DEFAULT false,
    ai_verification_score numeric(5, 2),
    created_at timestamptz DEFAULT now(),
    updated_at timestamptz DEFAULT now()
);
DO $$ BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'driver_profiles_referral_code_unique') THEN
        ALTER TABLE driver_profiles ADD CONSTRAINT driver_profiles_referral_code_unique UNIQUE (referral_code);
    END IF;
END $$;
CREATE INDEX IF NOT EXISTS idx_driver_profiles_user_id ON driver_profiles (user_id);
CREATE INDEX IF NOT EXISTS idx_driver_profiles_is_verified ON driver_profiles (is_verified);
CREATE INDEX IF NOT EXISTS idx_driver_profiles_is_online ON driver_profiles (is_online);
CREATE INDEX IF NOT EXISTS idx_driver_profiles_referred_by ON driver_profiles (referred_by);

CREATE TABLE IF NOT EXISTS driver_daily_earnings (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    driver_id uuid NOT NULL REFERENCES driver_profiles (id) ON DELETE CASCADE,
    earning_date date NOT NULL,
    amount numeric(10, 2) NOT NULL,
    created_at timestamptz DEFAULT now(),
    updated_at timestamptz DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_driver_daily_earnings_driver_date ON driver_daily_earnings (driver_id, earning_date);
CREATE INDEX IF NOT EXISTS idx_driver_daily_earnings_date_amount ON driver_daily_earnings (earning_date, amount);

CREATE TABLE IF NOT EXISTS driver_availability (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    driver_id uuid NOT NULL UNIQUE REFERENCES driver_profiles (id) ON DELETE CASCADE,
    is_online boolean NOT NULL DEFAULT true,
    latitude numeric(10, 7),
    longitude numeric(10, 7),
    speed_kmh numeric(5, 2) DEFAULT 0,
    heading_latitude numeric(10, 7),
    heading_longitude numeric(10, 7),
    heading_location_name text,
    available_for_human boolean NOT NULL DEFAULT true,
    available_for_parcel boolean NOT NULL DEFAULT true,
    updated_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_driver_availability_driver_id ON driver_availability (driver_id);
CREATE INDEX IF NOT EXISTS idx_driver_availability_geo ON driver_availability (latitude, longitude);
CREATE INDEX IF NOT EXISTS idx_driver_availability_online_geo ON driver_availability (is_online, latitude, longitude);
CREATE INDEX IF NOT EXISTS idx_driver_availability_updated_at ON driver_availability (updated_at);

CREATE TABLE IF NOT EXISTS rides (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id varchar(128) NOT NULL REFERENCES users (id),
    driver_id uuid REFERENCES driver_profiles (id),
    pickup_address text NOT NULL,
    drop_address text NOT NULL,
    pickup_lat numeric(10, 7) NOT NULL,
    pickup_lng numeric(10, 7) NOT NULL,
    drop_lat numeric(10, 7) NOT NULL,
    drop_lng numeric(10, 7) NOT NULL,
    ride_type varchar(20) NOT NULL DEFAULT 'human',
    payment_method varchar(20) NOT NULL DEFAULT 'cash',
    status varchar(30) NOT NULL DEFAULT 'searching',
    estimated_fare numeric(10, 2),
    fare_breakdown jsonb,
    otp_code varchar(4),
    otp_verified boolean NOT NULL DEFAULT false,
    otp_generated_at timestamptz,
    idempotency_key varchar(80),
    cancelled_idempotency_key varchar(80),
    cancelled_by varchar(10),
    cancellation_reason text,
    matched_at timestamptz,
    accepted_at timestamptz,
    started_at timestamptz,
    completed_at timestamptz,
    deleted_at timestamptz,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_rides_customer_id ON rides (customer_id);
CREATE INDEX IF NOT EXISTS idx_rides_driver_id ON rides (driver_id);
CREATE INDEX IF NOT EXISTS idx_rides_status ON rides (status);
CREATE INDEX IF NOT EXISTS idx_rides_created_at ON rides (created_at);
CREATE INDEX IF NOT EXISTS idx_rides_customer_status ON rides (customer_id, status);
CREATE INDEX IF NOT EXISTS idx_rides_customer_status_created ON rides (customer_id, status, created_at);
CREATE INDEX IF NOT EXISTS idx_rides_driver_status_created ON rides (driver_id, status, created_at);
CREATE UNIQUE INDEX IF NOT EXISTS uq_rides_idempotency_key ON rides (customer_id, idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_rides_driver_one_active ON rides (driver_id)
    WHERE status IN ('driver_en_route', 'driver_arrived', 'ride_started') AND deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS matching_queue (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id uuid NOT NULL REFERENCES rides (id) ON DELETE CASCADE,
    driver_id uuid NOT NULL REFERENCES driver_profiles (id) ON DELETE CASCADE,
    offer_expires_at timestamptz NOT NULL,
    driver_response varchar(20) NOT NULL DEFAULT 'pending',
    is_active boolean NOT NULL DEFAULT true,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_matching_queue_ride_id ON matching_queue (ride_id);
CREATE INDEX IF NOT EXISTS idx_matching_queue_driver_id ON matching_queue (driver_id);
CREATE INDEX IF NOT EXISTS idx_matching_queue_active_lookup ON matching_queue (driver_id, ride_id, is_active, offer_expires_at);

CREATE TABLE IF NOT EXISTS ratings (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id uuid NOT NULL REFERENCES rides (id),
    rater_id varchar(128) NOT NULL,
    ratee_id varchar(128) NOT NULL,
    rating integer NOT NULL,
    comment text,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ratings_ride_id ON ratings (ride_id);

CREATE TABLE IF NOT EXISTS device_tokens (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id varchar(128) NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token text NOT NULL UNIQUE,
    platform varchar(20) NOT NULL DEFAULT 'android',
    is_active boolean NOT NULL DEFAULT true,
    last_used_at timestamptz,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_device_tokens_user_id ON device_tokens (user_id);
CREATE INDEX IF NOT EXISTS idx_device_tokens_token ON device_tokens (token);

CREATE TABLE IF NOT EXISTS driver_location_history (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    driver_id uuid NOT NULL REFERENCES driver_profiles (id) ON DELETE CASCADE,
    ride_id uuid REFERENCES rides (id) ON DELETE SET NULL,
    lat numeric(10, 7) NOT NULL,
    lng numeric(10, 7) NOT NULL,
    recorded_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_location_history_driver_ride ON driver_location_history (driver_id, ride_id);
CREATE INDEX IF NOT EXISTS idx_location_history_recorded_at ON driver_location_history (recorded_at);

CREATE TABLE IF NOT EXISTS documents (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    driver_id uuid NOT NULL REFERENCES driver_profiles (id) ON DELETE CASCADE,
    document_type varchar(50) NOT NULL,
    document_number varchar(100) NOT NULL DEFAULT 'N/A',
    front_image_url text NOT NULL,
    ai_extraction_status varchar(20) DEFAULT 'skipped',
    is_verified boolean DEFAULT false,
    rejection_reason text,
    created_at timestamptz DEFAULT now(),
    updated_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_documents_driver_id ON documents (driver_id);

CREATE TABLE IF NOT EXISTS emergency_contacts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id varchar(128) NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    name varchar(100) NOT NULL,
    phone varchar(20) NOT NULL,
    relationship varchar(50),
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_emergency_contacts_user_id ON emergency_contacts (user_id);

CREATE TABLE IF NOT EXISTS sos_events (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id uuid REFERENCES rides (id),
    triggered_by varchar(128) NOT NULL,
    location_lat numeric(10, 7),
    location_lng numeric(10, 7),
    contacts_notified integer DEFAULT 0,
    created_at timestamptz DEFAULT now()
);

CREATE TABLE IF NOT EXISTS trip_share_tokens (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token varchar(64) NOT NULL UNIQUE,
    ride_id uuid NOT NULL REFERENCES rides (id) ON DELETE CASCADE,
    created_by varchar(128) NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_trip_share_tokens_token ON trip_share_tokens (token);

CREATE TABLE IF NOT EXISTS offers (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code varchar(30) NOT NULL UNIQUE,
    title varchar(100) NOT NULL,
    description text,
    discount_type varchar(10) NOT NULL DEFAULT 'pct',
    discount_value numeric(10, 2) NOT NULL,
    max_discount numeric(10, 2),
    min_fare numeric(10, 2),
    usage_limit integer,
    usage_count integer NOT NULL DEFAULT 0,
    is_active boolean NOT NULL DEFAULT true,
    expires_at timestamptz,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_offers_code ON offers (code);
CREATE INDEX IF NOT EXISTS idx_offers_is_active ON offers (is_active);

CREATE TABLE IF NOT EXISTS coupon_usages (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    offer_id uuid NOT NULL REFERENCES offers (id) ON DELETE CASCADE,
    user_id varchar(128) NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    ride_id uuid REFERENCES rides (id) ON DELETE SET NULL,
    created_at timestamptz DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_coupon_usages_user_offer ON coupon_usages (user_id, offer_id);

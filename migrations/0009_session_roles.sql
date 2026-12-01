-- The role a sign-in was made with, so one account can be a driver in one app and a customer in another.
-- NULL on sessions created before this, which fall back to the account's role.
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS role varchar(20);

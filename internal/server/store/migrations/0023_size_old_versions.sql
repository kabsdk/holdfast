-- How many old versions S3 keeps under a host's prefix, delete markers aside, from the daily listing. A decommissioned
-- host can be deleted only once none is left (decision 063); the bytes alone would miss empty ones.
ALTER TABLE hosts ADD COLUMN size_old_versions integer NOT NULL DEFAULT 0;

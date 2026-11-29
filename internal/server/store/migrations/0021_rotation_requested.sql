-- A rotation is in two steps (decision 061): the agent's certificate is revoked at once, and the new repository
-- password follows once the repository is free. Between the two the host is cut off, the server sets the password by
-- itself, and no enrollment code is issued, so the host never gets the old password again. Who asked and why go into
-- the audit entry of the second step; the last try and its error show on the host.
ALTER TABLE hosts
  ADD COLUMN rotation_requested_at timestamptz,
  ADD COLUMN rotation_requested_by text NOT NULL DEFAULT '',
  ADD COLUMN rotation_message text NOT NULL DEFAULT '',
  ADD COLUMN rotation_tried_at timestamptz,
  ADD COLUMN rotation_error text NOT NULL DEFAULT '';

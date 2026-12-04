-- A decommissioned host's records are deleted once S3 keeps none of its data (decision 062); its audit entries stay, and
-- the audit log is cut down by name for people who do not see every host. The names of the deleted hosts come from
-- their host.deleted entries, read on every such request.
CREATE INDEX audit_log_host_deleted ON audit_log (fqdn) WHERE action = 'host.deleted';

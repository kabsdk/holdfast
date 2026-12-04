# 016: Removal never deletes data, and decommission is separate

Status: accepted, 2026-11-21. **Amended by [decision 062](062-a-decommissioned-host-is-deleted-once-s3-is-empty.md)
(2026-12-04):** once S3 keeps none of a decommissioned host's data, the server deletes its records; the audit log
keeps its entries.

## Decision

- **Removal retires, it does not delete.** Removing a job or a host retires the repository with its last
  retention, and no data is deleted.
- **Decommission is the only way to delete a repository's data.** It is a separate action: the operator
  types the FQDN, a grace period applies, and the action is audited.

## Why

Removing a host from the config is routine. Destroying its backups is not, and the two must not be one
click apart. A host that has been removed is often exactly the host someone later needs to restore.

## Consequences

- Retired repositories stay visible and restorable.
- The length of the grace period is not specified yet.

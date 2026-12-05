# 062: A decommissioned host is deleted once S3 keeps none of its data

Status: accepted, 2026-12-04. Amends [decision 016](016-removal-never-deletes-data.md) (what a decommission leaves).
Built in 0.1-dev. **Amended by [decision 063](063-an-admin-deletes-a-decommissioned-host.md) (2026-12-05):** nothing
deletes the host by itself; an admin deletes it once S3 keeps none of its data, and until then every host's view says
why it cannot be deleted yet.

## Decision

- **The record stays while S3 keeps old versions.** After a decommission, the server goes on measuring the host's
  prefix, at once and then once a day. Until S3 keeps none of it, the host stays on the Overview, as decommissioned,
  and its page shows what was deleted, what S3 still keeps in old versions, the date they are gone, and its runs. It
  offers nothing to configure or run.
- **Once no version is left under `repos/<agent>/`, the server deletes the host's records**, by itself: the host, its
  credentials, runs, snapshots and their tombstones, and every other row that names it. There is no action to ask for
  it, and no wait.
- **Only `repos/<agent>/` counts.** Delete markers hold nothing and do not count: a lifecycle rule that expires only
  old versions leaves them for good. `escrow/<agent>.age`'s old version does not count either.
- **The audit log keeps the host's entries**, with a last one, `host.deleted`, written by the server: who asked for the
  decommission and when, when it ran, the objects it deleted, and when the prefix was found empty. The entries stay
  visible to the people whose bindings match the host's name, as before. The UI's audit log takes a typed agent name,
  and `#/audit/<agent>` opens it at one agent.
- **Nothing else is kept or added.** `host.deleted` does not list the snapshot IDs, so a search for one of them then
  finds nothing. A prefix that never empties, such as under Object Lock retention, keeps its host, and that raises no
  problem.
- **The name added again is a new host**, with no history. Added before its records are deleted, it keeps its history,
  as before.
- The off-site instance does the same with a host it decommissioned, against the off-site bucket.

## Why

- **A decommissioned host stayed for good.** It filled the Overview and `holdfast agent list` with hosts that had
  nothing left, and its page offered actions on a repository that no longer existed.
- **Hiding it was not enough.** Hiding it in the browser would have left it in the API and the CLI, with the rule in a
  client (decision 028: logic behind the API, never in a client).
- **Deleting it at once was too early.** Until the lifecycle rule expires the old versions, a storage admin can restore
  them outside Holdfast, and the host's record holds the password that opens them; without an escrow recipient it may
  be the only copy. The record also carries what the spec promises during that time: the date the data is really gone
  (B011), and the tombstones that say what Holdfast deleted.
- **Empty is measured, not assumed.** The daily listing of the prefix with its versions already gives the size; it now
  also counts the old versions. That holds whatever the rule's days were, or if they changed.
- **Automatic, because nothing is left to protect.** No data is deleted, only records about data that is gone. An
  action would need an endpoint, a CLI command, a button, a permission and its checks (UI = API = CLI) for no
  decision a person needs to make.
- **The escrow file is left out** because B011 asks for a lifecycle rule only under `repos/`, and no Holdfast key can
  delete a version for good (B009): counting it, many buckets would never empty.
- **The audit log is what remains.** It is append-only and names hosts by text, so it outlives them. The filter for
  people who do not see every host now takes the names the audit log can be about, those of the hosts that exist and
  of those deleted, instead of the hosts that exist; bindings match names, so the same people see the same entries.

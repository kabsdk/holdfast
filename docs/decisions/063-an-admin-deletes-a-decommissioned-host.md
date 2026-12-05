# 063: Nothing deletes a host by itself; an admin deletes it once S3 keeps none of its data

Status: accepted, 2026-12-05. Amends [decision 062](062-a-decommissioned-host-is-deleted-once-s3-is-empty.md) (who
deletes a decommissioned host). Built in 0.1-dev.

## Decision

- **An admin deletes a decommissioned host**, typing its name: **Delete agent…** on its page, or
  `holdfast agent delete <agent> --confirm <agent>` (`POST /api/v1/agents/{agent}/delete`). The permission is
  `host.decommission`, the one that deleted its data. Nothing deletes a host by itself.
- **Only once S3 keeps none of its data**, as the server last listed it: no current object and no old version under
  `repos/<agent>/`. What counts is unchanged from decision 062. Until then, the request is refused.
- **The reason it cannot be deleted yet is always shown.** Every host's view carries `deletable` and `delete_blocked`,
  a sentence the server writes. It names the step that comes first (remove, then decommission), the date the
  decommission runs, or what S3 still keeps and until when. A refusal gives the same sentence.
  - **Delete agent…** is in every agent's ⋯ menu for admins, greyed out with the sentence in its tip.
  - A decommissioned agent's page shows the sentence in full.
  - `holdfast agent show` prints it for a removed host.
- **The prefix is listed every hour after the date.** Once the date the data is really gone has passed and S3 still
  keeps some of it, the server lists the prefix every hour instead of once a day. The size now keeps the number of old
  versions, so an old version with no bytes still counts.
- **`host.deleted` is written by the admin**, with their reason, and keeps what decision 062 put in it.

## Why

- **Deleting is a decision, so a person should make it.** Under decision 062, the record went on a date nobody chose,
  a month after the decommission. Every other deletion in Holdfast is asked for by a person and audited under their
  name, and now this one is too.
- **The way to delete an agent could not be found.** Someone who retires a server looks for "delete". Holdfast had
  Remove, then Decommission, then nothing to do, and no screen said what stood in the way. A greyed-out
  **Delete agent…** with its reason is what they find first, and it tells them each step.
- **The server writes the reason, not a client** (decision 028). The UI and the CLI show the same sentence, and the
  refusal checks what the view says.
- **Still only once S3 is empty**, for decision 062's reasons. Until then the record holds the password that opens
  the old versions, and the date they are gone.
- **The last listing decides, not a new one made for the request.** The view and the refusal then always agree: the
  button is never enabled for a request the server refuses, nor greyed out for one it would accept. A listing that
  says "empty" cannot go out of date, because nothing writes under a decommissioned host's prefix. Listing every hour
  after the date keeps the wait short.

# 061: Holdfast enforces what it already promises: storage and check before a forget, audit before a run, a rotation that cuts off first

Status: accepted, 2026-11-29. Amends [decision 015](015-seven-day-retention-protection.md) (Prune now says why),
[decision 030](030-simplify-after-the-architecture-review.md) (the check before a prune),
[decision 038](038-rolling-a-repository-back.md) (a rollback past a rotation) and spec §3.5a (rotation).
Built in 0.1-dev.

## Decision

- **A run that prunes first tests the storage, and goes ahead only on storage that passes.** The daily run, Run
  retention now and Prune now test the host's storage contract (docs/storage.md) at their start, as the daily storage
  test does, and record it. On any failed check nothing is forgotten or pruned: the run fails, says which checks,
  is audited (`repository.prune_blocked`) and raises `HoldfastRetentionFailing`. A test that cannot finish fails its
  checks, so it stops the run too, and so does a check that cannot be tried: when the bucket says versioning is on but
  an upload gets no version ID to try deleting, B006 and B009 fail. There is no override: a storage check is an error that cannot be accepted, as at
  enrollment. Delete now prunes nothing, and is not held.
- **The structural check comes before the forget.** It used to come between the forget and the prune. A failed check
  now forgets nothing. The number of checks is the same: a forget always led to a prune. Delete now runs none.
- **A run starts only once its request is on record.** Run retention now, Prune now and Delete now write the run,
  their audit entry and, for Delete now, the snapshot's reason in one transaction. If any of it cannot be written,
  the run does not start and the host stays free for the next.
- **Prune now says why**, as a deletion does (decision 055): the API refuses it without a `message`, the CLI without
  `--reason` (`-m`), and the UI's button stays off until a reason is typed.
- **`holdfast agent rotate` cuts the host off first, at once.** It revokes the agent's certificate and the host's
  open enrollment codes in one transaction, audited as `agent.revoked`, whatever else runs. Then come the steps it
  always had: the new password added, checked and stored, the old key removed, the escrow file written, and a new
  enrollment code. While a forget or prune holds the repository, or when the password step fails, the host stays
  cut off and shows `rotation`, and the server finishes the rotation by itself: at the next maintenance pass once the
  repository is free, and 15 minutes after a failed try. No enrollment code is issued until the new password is
  stored, and `enroll-code` and enrollment refuse meanwhile, so the host never gets the old password again. Then
  `holdfast agent enroll-code` gives its code. An old key that a rotation could not remove is removed by the server by
  itself too; it used to need a second rotation.
- **A rollback can go back past a rotation, and leaves `keys/` as it is then.** It used to be refused, because only the
  old password's key was there then, which the server no longer has. A rotation adds a password to the same master
  key, so the data of then opens with today's password, and the old one, which a compromised host knows, does not come
  back. So a compromised host is cut off first, and what forged snapshots made the daily run forget is rolled back
  after. Should `keys/` be gone too, a rollback to a time after the rotation brings it back first.
- **What a revocation stops**: every new request, on connections already open too, since each request looks its
  certificate up. An upload already under way finishes, and so does a forget or prune that has started.
- **The compromised-host runbook says what an attacker can do to retention.** With the host's password and
  certificate it can add snapshots dated inside the periods a policy keeps, which take the places of the real ones,
  so the daily run forgets and prunes those. It needs no report to the server for that. It cannot delete anything
  itself. Tested with restic 0.19.1 and the default retention, on 40 daily snapshots: one forged snapshot per day,
  dated later that day, left 2 of the 19 real ones kept. One snapshot dated in the future changes nothing: restic
  ignores it in `--keep-within-*`. The runbook's steps: rotate at once, let a prune that runs finish, roll back to before
  a run that forgot real snapshots, Delete now the forged ones that remain, check what the daily run would forget,
  then enroll.

## Not done

- **A 7-day wait before every forget.** It is a guard in retention against forged snapshots, which decision 030
  declined. It would keep every snapshot a week longer, and fill the pending list for good, so the list would stop
  meaning that someone changed something. Against forged snapshots the floor is S3's old versions and a rollback.
- **A separate quarantine.** `holdfast agent rotate` is it.
- **Checking which snapshots an agent reported.** A compromised agent sends the reports too.
- **Conditional uploads in the gateway** (`If-None-Match`). Only the owning host writes its own files, so it would race
  only itself, and versioning keeps the first copy.
- **A SHA-256 check of each upload in the gateway.** restic verifies each file before it uploads it (0.16.4 and
  later), and names files after content encrypted with a random nonce, so nobody can know the name of a file that does
  not exist yet; the gateway never overwrites one that does. A host that writes bad files on purpose can name them
  correctly anyway. The gateway key cannot delete outside `locks/` (B005), so a check after the upload could not undo
  it, and a check before it would put every byte of every backup through the server's disk.
- **Jobs on the agents, an S3 key per host, a permissions system, or Object Lock as a requirement.** Each trades away
  central management, or adds a second place to keep in step, against a threat the above already meets.

## Why

Each of these is a promise Holdfast already made, kept only part of the way.

- **The storage contract is the floor** (spec §2.3): what a prune deletes stays in S3's old versions until the
  lifecycle rule expires them. The daily test found a broken floor and warned, and the daily run pruned anyway, for
  good. Only a clean test proves the floor: the version tests (B006, B009) need an upload to try, and B010 needs
  versioning to be readable, so each passes without a word when an earlier step fails.
- **A damaged repository is not pruned** (decision 030), but its snapshots were forgotten first, and those may be the
  ones that still restore.
- **Every action is audited** (CLAUDE.md). A run whose audit entry could not be written ran anyway, and Prune now's
  reason was kept only in that entry.
- **A rotation cuts a compromised host off** (spec §3.5a). It refused to start while a forget or prune ran, up to 6
  hours, and did its repository work, waiting up to 10 minutes for a lock, before it revoked anything. When the
  repository could not be reached, it never revoked at all. And since a rollback could not go back past it, undoing
  what the host did to retention meant leaving it connected while someone looked.
- **A state Holdfast caused clears by itself** (decision 059). A rotation that waits for the repository, and an old
  key a backup's lock kept in place, are finished by the server, not by a person running the rotation again.

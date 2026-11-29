# Runbook: a host is compromised

Use this when someone else may have had root on a host that Holdfast backs up. Root on the host can read
the host's restic password and its agent's private key, so assume both are known. The host has no S3 key
(decision 041).

What you can rely on (spec §2.3):
- The host reaches the bucket only through the server's gateway, with its agent's certificate. The gateway lets it
  read and add to its own repository, and delete its own lock files. It cannot delete or overwrite snapshots, and
  it cannot read any other host's repository. Every attempt is refused and audited (`gateway.refused`).
- Bucket versioning keeps every old object version until the lifecycle rule expires it, even against a
  compromised server (B006, B009, B010).

So the attacker can read this host's backups and add new snapshots, but cannot delete a snapshot through the gateway.
It can, though, add snapshots dated so that Holdfast's own daily run forgets and prunes the real ones: a snapshot
dated later on a day the policy keeps one of takes that day's place (decision 061). It needs no report to the server
for that. `holdfast agent rotate` stops it. What was pruned stays in S3's old versions until the lifecycle rule expires
them, and a rollback brings it back.

## 1. Cut the host off

1. **First, see what the daily runs forgot.** `holdfast prunes web01.example.com` lists each run since the
   compromise and the snapshots it forgot. If one forgot snapshots you want back, roll the repository back to a time
   before it now (spec §3.5b, `holdfast agent rollbacks web01.example.com`), and rotate right after: a rollback to a
   time before a rotation is refused, because it would bring back the old password's key. While a rollback runs, the
   gateway refuses the host's writes.

2. **Rotate the repository password and unpin the agent's certificate:**

   ```
   holdfast agent rotate web01.example.com -m "INC-1234: suspected compromise"
   ```

   This revokes the agent's certificate at once, then adds a new restic password, removes the old one and issues a
   new enrollment code (spec §3.5a). The escrow file in the bucket gets the new password. From now on the host's
   certificate gets nothing from the server, not even its own repository: its backups fail. An upload already under
   way finishes.

   If a forget or prune holds the repository, or the new password cannot be set yet, the answer says so (`pending`)
   and the host shows `rotation`: it is cut off all the same, and the server sets the password by itself. There is no
   enrollment code until it has. If the old key could not be removed, the server removes it by itself too.

3. **Look for restic passwords added outside Holdfast.** If `holdfast agent show` lists any (the
   `foreign_keys` alert), an attacker may have added one before the rotation, and it is still there. Remove each
   one you did not add, with plain restic, the maintenance key and the new password from the escrow file, then
   acknowledge:

   ```
   restic -r s3:https://s3.example.internal/holdfast/repos/web01.example.com key remove <id>
   holdfast agent acknowledge web01.example.com
   ```

4. **Change the PostgreSQL passwords it had.** An agent with PostgreSQL connections (`holdfast agent connection list
   web01.example.com`) holds their passwords, and the backup user reads every database. On each database server,
   give the backup user, and the restore user if there is one, a new password, then set it in Holdfast, which sends it
   to the agent only once it enrolls again:

   ```
   holdfast agent connection set web01.example.com main --url "…" --user holdfast_backup \
     --password-file /root/holdfast_backup.pw -m "INC-1234: new password"
   ```

   Give `--url` and `--user` as `connection list` shows them, and `--restore-user` with
   `--restore-password-file` too if the connection has one.

There is no S3 key to delete: a host never had one.

## 2. Find the last good snapshot

The attacker may have added snapshots, and may have changed files before the last few backups.

- `holdfast snapshot list web01.example.com --all` lists every snapshot, with any **Not made by Holdfast**
  (snapshots no agent reported) and any that **disappeared**.
- `holdfast snapshot changes web01.example.com <id>` shows what changed between two snapshots: names and
  metadata, never contents. Look for changes to binaries, `/etc`, SSH keys, cron jobs and systemd units
  around the time of the compromise.
- The snapshot just before the first suspicious change is the last good one. Note its ID.

## 3. Clear out forged snapshots

Forged snapshots can carry any time, and those the agent reported look like the others. A time that fits no
schedule of the job is a clue, not proof: judge by what changed (`snapshot changes`). A rollback in step 1 to a time
before the first forged snapshot leaves none of them behind.

1. **Let a running forget or prune finish.** A revocation does not stop one that has started; `holdfast prunes
   web01.example.com` shows it while it runs.
2. **Delete the forged snapshots that remain**, now: `holdfast snapshot delete web01.example.com <id>... --now
   --confirm web01 --reason "INC-1234: forged"`. A deletion that waits 7 days would still be waiting when the daily
   run starts again, once the host has enrolled.
3. **Check what the daily run would forget next**: `holdfast pending web01.example.com`. Nothing you want to keep
   should be on it.

## 4. Rebuild or clean the host, and enroll it again

1. Rebuild the host, or clean it if you are sure you can. Restore what you need from the last good
   snapshot. Once it is enrolled, a restore runs through its agent (spec §5.4).
2. Install the agent, and enroll it with the code `holdfast agent rotate` printed. A rotation that had to wait printed
   none: once the host no longer shows `rotation`, `holdfast agent enroll-code` gives one. Enrolling makes the agent a new
   key and certificate, and the server pins that one. If the code has expired (after 15 minutes), get a new one:

   ```
   holdfast agent enroll-code web01.example.com
   ```

3. Check that the next backup succeeds: `holdfast agent events web01.example.com`.

## 5. Keep the record

Every step above is in the host's history and in the audit log, with who did it and when:
`holdfast audit --host web01.example.com`. The revocation is `agent.revoked`, the new password `host.rotated`, the removal of the old key
`repository.key_removed`, the new escrow file `escrow.written`, the new enrollment `agent.enrolled`, and anything
the gateway refused the host `gateway.refused`.

There is no offline bundle of passwords to renew (decision 047): the escrow file in the bucket holds the new password,
and the recovery file, which only opens it, stays as it is. The old escrow file's versions, with the old password,
remain until the lifecycle rule expires them.

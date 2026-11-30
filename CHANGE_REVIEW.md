# Change review

How a change to Holdfast, a branch or a pull request, is reviewed, by a person or an agent such as Codex, and how
the reviewer and the author settle what they disagree on. A review exists to get the change right and merged. It is
not a report on everything that could be different.

## Before you start

- Read [CLAUDE.md](CLAUDE.md): its rules the code must never break are the first thing to check. Then read the parts
  of [docs/spec.md](docs/spec.md) and [docs/decisions/](docs/decisions/) the change touches, and what the change says
  about itself (the pull request's description, or the commit messages).
- Review the change, not the codebase: `git diff origin/main...HEAD`, plus whatever code around it you need to read
  to judge it.
- Look, don't touch. Do not edit, commit, push or comment on GitHub unless you are asked to. `go vet ./...` and
  `go test ./...` are fine to run; run `make e2e` only when asked, as it shares ports and containers with other runs.
  Never connect to hosts outside your machine.

## What to look for

In this order:

1. **Bugs the change adds**: an input or a state that gives a wrong result, a crash, lost data or a security hole.
2. **Rules it breaks**: CLAUDE.md's rules, the spec and the decision records.
3. **What it leaves out**: tests for the behaviour it changes; `docs/spec.md`, `website/index.html` and
   `CHANGELOG.md` where behaviour changed.
4. **Simplifications** that remove real complexity from the change.

Leave out style that `gofmt` or `go vet` handle, naming taste, restructuring the change does not need, and problems
that were there before. Mention up to three of those last ones at the end, one line each, under "Seen, not from this
change".

## Each finding

- Check it before you report it. Follow the code path; where you can, show it with a test or a command. If you could
  not check it, say "unverified".
- One finding per problem, in this form:

  ```
  [must-fix] internal/agent/agent.go:575 · the problem, in one line
  When: the input or state, and what goes wrong.
  Fix: the change to make, in a sentence or a short snippet.
  ```

- **must-fix**: a bug, a security hole or a broken rule. **should-fix**: a missing test or document, or a real
  simplification. **nit**: trivial only; at most three.

## The review

- First line, the verdict: "Ready to merge", "Ready once the must-fixes are in", or "Needs rework: why, in one
  sentence".
- Then the findings, the most severe first. No introduction, no summary of what the change does, no praise.
- At most ten findings and about 60 lines. If there are more, give the ten that matter most and say how many others
  there are, and of what kind.
- Nothing wrong is a one-line review. That is a good outcome.

## When the author disagrees

The aim is a solution both sides accept, not a winner.

- The author answers each finding with one of: "Fixed in <commit>", "Counter: <another way>", or "Won't fix:
  <reason>".
- **A fact is settled by evidence.** If the question is what the code does, a test or a reproduction decides, and
  whoever it proves wrong lets it go.
- **A preference is settled by a compromise.** When both ways work and the difference is taste, the reviewer names in
  one line what each side cares about and proposes one compromise that keeps both. When the cost is small, accepting
  the author's way is a fine compromise.
- **Two rounds per finding at most.** Still open after that, it goes to the owner, kabsdk: each position in one or
  two lines, the compromise on offer, and a recommendation. The owner decides; there is no third round.
- Settled points stay settled. A reply round brings no new findings unless they are must-fix.
- CLAUDE.md's rules, the spec and the decision records are not up for compromise in a review. Changing one is a new
  decision for the owner.

## Re-review

Look only at the fixes for earlier findings and at code added since the last review. Answer with the verdict line
and whatever is still open.

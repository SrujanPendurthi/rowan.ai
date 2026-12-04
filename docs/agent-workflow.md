# Agent Workflow

Roles are in `AGENTS.md`. This file covers how they hand work to each other. Background: `docs/superpowers/specs/2026-11-30-agent-roles-design.md`.

## Models and fallbacks

| Role | T3 provider and model | Fallback |
|---|---|---|
| Orchestrator | Claude, Opus | None |
| Analyst and reviewer | `antigravity`, `gemini-4-hydrogen` | `gemini-3.8-flash`; Haiku if the Google quota is exhausted |
| Implementer | `codex`, `gpt-6.2-sol` | Sonnet |

Use a fallback when the primary reports a usage limit. Tell the user. Never let a model review its own code.

## Loop for one plan task

1. **Slice.** Opus splits the task into slices. A slice is one committable, testable change on the feature branch.
2. **Build.** Sol implements one slice test-first, runs its tests, and leaves the change uncommitted. One delegate per slice.
3. **Commit.** Hydrogen reads the diff, commits it on the feature branch with a conventional message, and reports the SHA.
4. **Review.** Hydrogen reviews the commit range and re-runs the relevant tests in its own worktree (`role: "review"`, `isolation: "worktree"`). It does not edit.
5. **Continue.** On a low-risk slice, Sol starts the next slice after the commit, during the review. On a high-risk slice, Sol waits.
6. **Route.** Opus discards false findings and puts valid ones in Sol's next brief, blockers first. Findings left after the last slice get a fix slice.
7. **Accept.** Hydrogen runs the full suite. Opus reads the whole task diff, then accepts it or sends fixes to Sol.
8. **Document.** Hydrogen updates the README, roadmap, plans, runbooks and changelogs, and commits them. Opus checks claims against the code.

High-risk: auth, sessions, secrets, credit ledger, migrations, entity-resolution thresholds, `UNVERIFIED_LOW_CONFIDENCE` rules, export gating.

Rules:

- One writer per checkout. `make test` runs `npm ci`, which replaces `node_modules`, so testers use a worktree.
- A new worktree starts from the last commit. Uncommitted edits do not reach it.
- Start Postgres (`make db-up`) before briefing a tester. A worktree agent cannot run commands in the main checkout.
- Agents do not message each other. Opus routes findings.
- Opus does small lookups itself.
- Briefs exclude secrets and customer data.
- Hydrogen owns version control: branches, commits, stack order, and rebases of unmerged feature branches. Sol and Opus do not commit.
- Plan approval covers feature-branch commits. Merge to `main` and push each need the user's request; Hydrogen performs them when asked.
- Hydrogen commits in the shared checkout only while no other agent writes there.

## Brief checklist

Start with "Read `AGENTS.md` first": Hydrogen does not load it automatically. Then state the role, the task, the exact SHA or commit range (copied from `git rev-parse`), files in scope, what not to touch, the commands to run, and the report format below.

## Report formats

**Digest**
- Answer first.
- One `path:line` citation and exact quote per claim.
- Unknowns.
- Not checked.

Opus reads the source itself for high-risk areas and for anything a decision rests on.

**Review finding**
- Severity: blocker, important or minor.
- `path:line` and exact quote.
- Concrete failure scenario.
- Suggested fix.
- Reproduced or read-only.

End the review with a "not checked" list.

**Test run**
- SHA and exact command.
- Exit code, not hidden by a pipe.
- Pass, fail and skip counts per suite.
- Absolute log path.

Report failures; do not fix them.

**Implementation**
- Commit SHA and files changed.
- Tests run and results.
- Deviations from the brief.
- Assumptions and follow-ups.

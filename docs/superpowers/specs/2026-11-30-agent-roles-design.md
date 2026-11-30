# Agent Roles Design

Status: approved 2026-11-30. Date: 2026-11-30.

## Intent

Use three subscriptions (Claude, ChatGPT, Google AI) as one team. Optimize for quality and speed. Saving Opus usage is not a primary goal, but Opus context should hold what matters rather than raw bulk.

## Roles

| Agent | Owns | Does not do | Fallback |
|---|---|---|---|
| Opus (Claude) | User interface, research direction, plans, orchestration, end-of-task code review, final judgment | Bulk reading, routine code | None |
| Hydrogen (`gemini-4-hydrogen` through Antigravity) | Large-context digests, documentation, independent test runs, log triage, browser click-throughs, lockstep review of Sol's code | Product code, design decisions, final approval | `gemini-3.8-flash`; Haiku if the Google quota is exhausted |
| Sol (`gpt-6.2-sol` through Codex) | All product code and its tests | Plans, approval of its own work | Sonnet |

Opus writes plans and architecture decisions. Hydrogen drafts the README, runbooks and changelogs after the code settles; Opus checks their claims against the code.

## Goals

- Every slice of code is read by a second model while the work is still in progress.
- Opus reviews each plan task before it counts as done.
- Review does not leave Sol idle, except on high-risk slices.

## Non-goals

- A scheduler, agent framework or automation script. T3 `delegate_task` is the mechanism.
- Agents talking to each other directly. Opus routes every finding.

## Anti-goals

- A digest that silently drops the fact that mattered.
- An agent's report repeated to the user as something Opus verified.

## Approaches to lockstep review

| Approach | Trade-off |
|---|---|
| A. Pipelined: Hydrogen reviews finished slice N in its own worktree while Sol builds slice N+1 | Fast. A finding can arrive after N+1 depends on the flaw. |
| B. Live: Hydrogen watches Sol's checkout | Earliest feedback. Reads half-written code, needs polling, and floods Sol with stale findings. |
| C. Blocking: review and fix slice N before N+1 starts | Safest. Sol waits for every review. |

Chosen by the user: A by default, C for high-risk slices.

High-risk means: auth, sessions, secrets, credit ledger, migrations, entity-resolution thresholds, `UNVERIFIED_LOW_CONFIDENCE` rules, and export gating.

## Loop

1. Opus splits each plan task into slices. A slice is one committable, testable change on the feature branch.
2. Sol implements one slice test-first, runs its tests, commits, and reports the SHA. One Sol delegate per slice.
3. Opus starts a Hydrogen delegate with `role: "review"` and `isolation: "worktree"`. The brief names the commit range. Hydrogen reviews it, re-runs the relevant tests, and returns findings without editing.
4. Low-risk slice: Sol starts the next slice at the same time. High-risk slice: Sol waits.
5. Opus discards false findings and puts valid ones in Sol's next brief. A blocker goes first. Findings left after the last slice get a fix slice.
6. After the last slice, Hydrogen runs the full suite. Opus then reads the whole task diff, with extra care on high-risk code, and accepts it or sends fixes to Sol.
7. Hydrogen updates affected docs. Opus checks them.

One writer per checkout. Hydrogen uses its own worktree because `make test` runs `npm ci`, which replaces `node_modules`. Both worktrees can use the same Postgres server; the test helpers create separate databases.

## Report formats

- **Digest:** answer first; a `path:line` citation and exact quote per claim; unknowns; a "not checked" list. Opus reads the source itself for high-risk areas and for anything a decision rests on.
- **Review finding:** severity, `path:line`, failure scenario, suggested fix, and whether it was reproduced.
- **Test run:** SHA, exact command, exit code, pass/fail/skip counts, log path. Hydrogen reports failures and does not fix them.

Opus attributes results it did not verify to the agent that produced them. Opus does small lookups itself rather than delegating them.

## Constraints

- The user accepts Google processing the whole repo. Briefs still exclude secrets and customer data.
- Plan approval covers feature-branch commits. Merge and push each need the user's request.

## Implementation

- `AGENTS.md`: replace the single "Implementation Engineer" role with this table and "your brief sets your role". Domain rules stay shared and unchanged.
- `docs/agent-workflow.md`: the loop, report formats, brief templates and fallbacks.
- Project memory: the role split, models and fallbacks.
- No `CLAUDE.md` or `GEMINI.md` unless the trial shows an agent ignores `AGENTS.md`.

Trial: Hydrogen reviews `feat/web-v1` in a worktree and re-runs its tests; Opus checks the findings. This tests delegation, digest quality and whether Hydrogen follows `AGENTS.md`. It does not test the pipelined loop, which first runs on Plan 5.

## Left to the builder

Slice size, reasoning effort per brief, and the exact template wording.

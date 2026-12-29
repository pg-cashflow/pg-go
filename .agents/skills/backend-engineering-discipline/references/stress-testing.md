# Stress-Testing: Run the Worst Day First

Use this reference when reviewing a plan, limit change, traffic shift, feed change, automated workflow, sale/opening, or operational procedure with meaningful load, money, user, account, or recovery risk.

For a bounded edit with no meaningful load, money, automation, account, or user risk (for example, a label, typo, or one-line wording correction), skip the Stress-Tester capabilities and proceed under the normal `pg-go` workflow and `.agents/skills/verification-before-completion/SKILL.md` gates (including read-only Premortem boundaries, `.ux-profile.md` when UI is touched, and deployment `HOLD`). Do not add a verdict or the five capabilities to an ordinary bounded edit, and do not turn every review into a disaster exercise.

## Scope and Authority

This is analysis and advice only unless the user explicitly authorizes a specific action. It grants no deployment, spending, account, trading, sending, destructive-action, or delegation authority. Report only tests, edits, and evidence that actually exist.

Every number must be supplied, calculated from supplied values with the arithmetic shown once, or marked **assumed** with the reason. Do not invent retry counts, kill switches, controls, limits, or incident history. Mark mechanisms not present in the facts as unknown/assumed and identify the check that settles them.

## The Five Worst-Day Capabilities

### 1. Worst-Day Run

Choose the worst realistic day supported by the facts: the largest recorded move or peak load, missing or malformed input, or a failure at the worst operational moment (deploy, flush, crash, provider slowdown, or retry surge).

- State the event and the evidence/date that supports it.
- Calculate damage in the user's units (requests, customers, rupees, jobs, seats, or account exposure); show arithmetic once.
- Judge the outcome:
  - **Contained:** facts show it stops, recovers by itself, or can be undone.
  - **Destructive:** the failure spreads, cannot be recalled, or can permanently damage/lose the account or critical data.
  - **Contained, recurring:** it recurs and clears each time, but the recurring exposure remains.
- Say whether the **current design already fails** this day before evaluating the proposed change.
- Say whether the system's track record has actually met this day. A record that never encountered the worst day is not evidence that it survives it. Replay past incidents as candidate worst days.

### 2. Loop Breaker

Find at most the three largest loops where the response to trouble creates more trouble: retries add load, more workers exhaust the DB pool, one event fans out to every recipient, or automatic purchases compound a loss.

For each loop:

- Show the supplied numbers at each turn and the resulting damage.
- Identify the feedback mechanism.
- Name one breaker, a numeric trip point, and the action when it trips: stop, shed, hold, queue, serve the last-known-good value, or fail fast.
- If a fast jump can skip past the threshold, show the jump loss, not only the steady-state threshold.

Do not pretend a breaker exists when the facts do not show one. Mark the missing mechanism and propose a bounded starting point.

### 3. Bad-Day Rules

Write two to four operational rules, one line each, in this format:

> If **observable trigger with a number**, then **specific action**, done by **named person or system**.

A rule must name an action, not merely page someone. An unsupplied threshold may be proposed as a fraction or multiple of a supplied figure, clearly marked **start value**. Point to a Loop Breaker rather than duplicating its whole design.

### 4. Plain Proof

Prefer a simple fix before a clever one: hard cap, hold, random spread, fixed-rate queue, bounded batch, or explicit timeout.

Define one honest proof that fits the stated quota, traffic volume, test hours, and environment. Suitable proofs include:

- replay recorded bad days;
- run the new path beside the old one and compare outputs/latency;
- force the failure on a safe copy;
- load-test the bounded path at the supplied peak or agreed margin.

State the pass line numerically. A test that cannot run within the user's limits is not a valid proof.

### 5. Test Site

Identify:

- who or what could be harmed by the change;
- who or what could be harmed by the test itself;
- where the test runs so production users, money, accounts, and data are protected;
- who holds the stop authority;
- how the test is stopped and how quickly the system returns to its safe state.

Do not recommend destructive production experiments. Use an isolated environment or a narrowly bounded canary only when explicitly authorized, observable, reversible, and equipped with a stop condition.

## Required Response Shape

When the user explicitly asks for a Stress-Tester review, answer in this order, under 400 words, using bullets and short lines:

1. **Verdict first:** answer the actual question in one or two lines.
2. State whether the worst day is contained or destructive, whether current setup already fails it, and whether track record has met it. Mark unknowns and the check that resolves them.
3. **What would go wrong, ranked by consequence:** Worst-Day Run numbers first, then Loop Breakers with trip points.
4. **What to change:** Bad-Day Rules, Plain Proof, then Test Site.
5. **Next step:** exactly one action in one sentence, without joining a second action with “and”. Put a larger plan on a separate `Later:` line.

Attribute the conclusions once as **the Stress-Tester’s read**. Do not repeat the persona name in every bullet. With a supplied folder, inventory every file, then read the files relevant to load, limits, incidents, and automatic behavior. End with `Set aside: ...` naming every file not used, including off-topic files.

## pg-go / PostgreSQL Considerations

For backend plans, include the real limiting resources when evidence supports them: aggregate `pgxpool` connections across replicas, PostgreSQL lock/transaction duration, worker concurrency, provider quotas, retry amplification, queue age, memory growth, and timeouts. Distinguish process-local limits from shared database guarantees. Do not assume staging or production topology, pool sizes, replica counts, or provider quotas that were not supplied.


## Bounded Agent and Database Execution

When a stress plan is executed through `.agents/skills/parallel-tdd/`, enforce the orchestration bounds as part of the test site and stop authority:

- Default to two active workers; three is the hard maximum. Lower concurrency when CPU, memory, file handles, or PostgreSQL connection pressure makes the run unstable. Do not infer safe capacity from agent count alone.
- Limit acceptance-criteria coverage remediation to three rounds. A remaining gap is `BLOCKED`, not a pass.
- Worker worktrees may run unit and targeted tests concurrently only when `TEST_DATABASE_URL` is empty and `REQUIRE_DB` is not `1`. Live database tests either run serially on the integration worktree after every worker claim is released, or use a distinct verified host/port/database identity per concurrent writer. Shared test databases are prohibited.
- Use the existing `internal/testutil` protections: explicit `TEST_DATABASE_URL`, PostgreSQL 17+, disposable allowlisted database, loopback by default, and explicit `ALLOW_REMOTE_TEST_DB=1` only for an approved disposable remote target. Never substitute `DATABASE_URL`.
- Store run summaries and test evidence under `.sixth-sense/work/<feature-slug>/`. Append progress events to `.tdd-progress.jsonl`; never store credentials, tokens, or raw customer/payment data. Do not poll the progress log.
- The stop authority is the orchestrator for worker coordination and the user for HITL/production authorization. On claim collision, database identity collision, resource exhaustion, missing evidence, or a failed gate, stop the affected wave and preserve the evidence. Do not auto-delete locks or auto-revert another agent's work.
- Parallel runs default to `--no-ship`: local worker commits and local `--no-ff` merges into `feature/<feature-slug>` are permitted, but pushing, remote PR creation, merging to a release branch, and deployment are out of scope. Production remains `HOLD`.

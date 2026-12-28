# Debugging Discipline

> **Sixth Sense Integration:** Use this reference for *incident-vs-bug triage*, symptom framing, bisection, and cognitive bias killers. Execute the concrete 6-phase `pg-go` debugging loop, commands, and `.sixth-sense/learnings.jsonl` logging via `.agents/skills/diagnosing-bugs/SKILL.md`.

When something is wrong, the senior reflex is not "I bet I know what it is" — it is "let me see the data".

## The Discipline

1. **Choose Mode:** Active incident (mitigate first, root-cause after) vs Stable bug (investigate fully, fix once).
2. **Define the Symptom Precisely:** when it started, who sees it, what fraction, exact behavior vs expected behavior.
3. **Where Before What:** map where the symptom is visible (traces, slow query log, error rate by route, `pg_stat_activity`, recent deploy diff) before querying.
4. **Reproduce:** failing automated test > local dev repro > staging repro > synthetic load. A bug you cannot reproduce is not fixed; it is hidden.
5. **Bisect:** `git bisect`, timestamp range, tenant/property slice, or minimal input.
6. **One Hypothesis at a Time:** predict what you will see if true, check, confirm or kill.
7. **Document As You Go:** two sentences per step (saw, tried, ruled out).

## Mode One: Active Incident

- **Stop the bleed first:** roll back, flip flag off, throttle/block bad traffic.
- **Capture state before restarting:** logs, metrics, query plans, goroutine dumps (`pprof`). Restarting destroys evidence.
- **Root-cause after mitigation** and write the postmortem.

## Mode Two: Stable Bug

- Reproduce deterministically in a failing test (**red**).
- Find the root cause, not the first suspect.
- Fix the cause, not the symptom.
- Keep the permanent regression test (**green**).

## Bias Killers

- **Pattern matching** ("saw this last week"): treat fresh, then compare.
- **"It cannot be X"**: check X anyway.
- **Confirmation bias**: read the data, not your theory.
- **Survivor bias**: failing requests often never reach success logs.
- **First-thing-that-changed**: verify what else changed in the same window.

## Quick Decision Guide

| Situation | Reflex |
|---|---|
| Vague "it's slow / broken" report | Define exact symptom (when, who, fraction, expected vs actual) first |
| Live customer impact | Mitigate first; capture state before restart; root-cause after |
| Reproduces locally | Pin as failing regression test before editing production code |
| Two changes in bad window | Bisect (code, data, or config) |
| Tempting "quick fix" | Write the regression test first |

# Local Work Evidence

Store durable per-feature execution evidence under `<feature-slug>/`: integration summary, wave history, test/coverage results, read-only review findings, and the required nine-row closeout report. Append milestone events to `.tdd-progress.jsonl`; never rewrite it or record secrets, tokens, database URLs, or unnecessary PII.

Runtime claim files live under `claims/` and are gitignored. They coordinate only worktrees sharing one local Git common directory; they are not distributed locks. Do not delete a stale claim without HITL recovery and an audit record.

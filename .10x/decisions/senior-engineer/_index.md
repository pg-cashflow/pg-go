# Senior Engineer — Decision Index

**Status:** Repository discovery baseline accepted (2026-12-29); operational `[UNKNOWN]` items remain open and acceptance of observed facts does not approve architecture or release readiness.

## Cross-cutting operating rule

Do not treat reverse-engineered observations as accepted decisions. Verify `[DISCOVERED]` records against the current branch and relevant production evidence before relying on them. Keep one feature/domain per file and update this index whenever a record is added, accepted, superseded, or closed.

## Initial coverage

No per-domain baseline created during initial discovery by design; create feature/area records when a scoped handoff requires them.

## Active feature decisions

- [`bulk-mark-paid`](bulk-mark-paid.md) — File-by-file implementation plan, lock-order & OTP gotchas, and rollback strategy for Sixth Sense Phase 4 (Proposed — Phase 3 complete, paused for approval).

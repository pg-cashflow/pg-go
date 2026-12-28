# Learnings Ledger

File: `.sixth-sense/learnings.jsonl` (one JSON object per line, append-only).

## When to Read

- Before `diagnosing-bugs` Phase 1.
- Before `requesting-code-review` dispatches `dylan-dog`.

Filter for entries whose `files`, `packages`, or `tags` overlap with the task.

## When to Write

Append an entry **only** for non-obvious, reusable pitfalls (skip trivial typos or one-off bugs).

## Schema

```json
{"date":"2026-12-27","discovered_by":"diagnosing-bugs","packages":["internal/postgres"],"files":["internal/postgres/ledger.go"],"tags":["postgres","money","concurrency"],"summary":"One-sentence description of the pitfall and why it happens.","mitigation":"Concrete check or pattern that prevents it."}
```

Allowed `discovered_by` values: `"diagnosing-bugs"`, `"requesting-code-review"`, `"dylan-dog"`, `"verification-before-completion"`.

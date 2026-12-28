---
name: test-driven-development
description: Stack-aware Red-Green-Refactor TDD workflow with mandatory behavior listing before the first test. Includes dedicated references for Go/PostgreSQL (pg-go), frozen embedded vanilla web (pg-go/web/), and sibling React/Vite/TS (pg-react/).
---

# Test-Driven Development

## The Iron Law

Write the failing test before the production code. Verify it fails for the expected reason (**red**), implement the minimal code to pass (**green**), then refactor cleanly (**refactor**).

## Before the First Test: List Behaviors

Before writing any test, explicitly list the behaviors and edge cases to cover:
- Happy path(s)
- Boundary values (0, negative, max, empty, nil, single-item, duplicate)
- Money/ledger invariants (integer paise, no float rounding, double-entry conservation)
- Auth/tenant boundaries (missing token, wrong role, missing capability grant, cross-property IDOR)
- Concurrency/idempotency (duplicate webhook/txn ID, concurrent writes)
- Error contract (`{ "error": "...", "code": "domain.reason" }` matching `CONTRACT.md` & `internal/apierr/error-codes.json`)

This step surfaces undeclared bugs *before* code is written instead of deferring them to review.

## Stack References (load via `crossroad-stack`)

- **Go / PostgreSQL (`pg-go`):** `references/go.md`
- **Embedded vanilla web (`pg-go/web/`):** `references/embedded-web.md`
- **Sibling React 19 / TS / Vite / Vitest (`pg-react/`):** `references/react.md`
- **Shared discipline:** `references/minimal-implementation.md`, `references/seams-and-interfaces.md`

## Refactor Step Tags

During Refactor, check for:
- `delete` — dead code or unused helpers
- `stdlib` — replace custom logic with Go/Web standard library
- `native` — use native PostgreSQL/SQL constraints or types where clearer
- `yagni` — remove speculative abstractions not required by a test or spec
- `shrink` — simplify overly verbose control flow without losing clarity

## Verification

Run the stack's fast targeted test after each green step, and run `verification-before-completion` before declaring done.

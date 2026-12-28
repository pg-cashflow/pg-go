---
name: domain-modeling
description: Builds and maintains .sixth-sense/CONTEXT.md as a living domain knowledge base for PG Cashflow without duplicating CONTRACT.md or ADRs.
---

# Domain Modeling

Maintain `.sixth-sense/CONTEXT.md` as the concise, living domain vocabulary and invariant index for `pg-go`.

## Boundaries

- `CONTEXT.md` is **not** a replacement for `CONTRACT.md`, `docs/` ADRs, `.ux-profile.md`, or `.sixth-sense/spec.md`.
- Link to canonical sources instead of copying full schemas or long specs.
- Keep ADR references minimal; never invent or silently turn assumptions into accepted decisions.

## What Belongs in `CONTEXT.md`

- Core domain terms and invariants (e.g., integer **paise**, double-entry conservation, tenant isolation, property scoping).
- Decision log entries (`D-00`, `D-01`, ...) with status (`Accepted` / `Superseded` / `Open`), brief rationale, and link to spec/ADR.
- Repository boundary notes (`pg-go` Go backend, `pg-go/web/` frozen vanilla shell, sibling `pg-react/` React/Vite app).
- Cross-cutting UX/security constraints (pointing to `.ux-profile.md`, `CONTRACT.md`).

## When to Update

- After `roundtable` settles a non-trivial design decision.
- When `dylan-dog` Premortem turns an accepted risk or mitigation into a tracked decision.
- When a new domain concept or invariant is introduced in `pg-go`.

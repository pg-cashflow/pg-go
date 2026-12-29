# Agent Instructions

## UI / UX Standards

Read `.ux-profile.md` before changing any layout, color, typography, spacing, overlay, form, motion, or microcopy.
Run a pre-flight UX audit against the VectorLab rules (`anti-slop`, `colour-palette`, `spacing`, `typography`, and the hard gate) before declaring UI work done.
Note: `pg-go/web/` is the embedded Go-served UI; keep edits minimal and aligned with `.ux-profile.md`.

## Sixth Sense Workflow (Project-Local)

Project-local engineering skills live in `.agents/skills/` (adapted from `dariovr1/sixth-sense`, MIT; see `.sixth-sense/NOTICE.md`). Persistent workflow state lives in `.sixth-sense/`:

- **Bootstrap & routing:** Read `.agents/skills/using-sixth-sense/SKILL.md` for the signal table (diagnose → feasibility → TDD → roundtable/spec → verification & review).
- **Model preferences:** `.sixth-sense/model-preferences.md` (`opus-review: true`, `opus-routing: true`; Opus reserved for second opinions, novel design, and round-5 escalation).
- **Living context & state:** `.sixth-sense/CONTEXT.md` (domain invariants & minimal ADR pointers), `.sixth-sense/spec.md` (active spec), `.sixth-sense/progress.md` (Heavy Workflow ledger), `.sixth-sense/learnings.jsonl` (non-obvious pitfalls).
- **Mandatory gates:** Vertical-slice Red-Green-Refactor (`test-driven-development`), evidence-based checks (`verification-before-completion`), read-only two-pass adversarial review (`requesting-code-review` + `dylan-dog` + configured Opus second opinion), and backend engineering discipline (`backend-engineering-discipline`).
- **Backend Engineering Discipline (`backend-engineering-discipline`):** Umbrella skill at `.agents/skills/backend-engineering-discipline/SKILL.md` with **14 on-demand reference gates**: `auth-and-authorization`, `think-before-coding`, `testing-with-discernment`, `security-discipline`, `query-discipline`, `performance-and-scaling`, `production-resilience`, `migration-safety`, `idempotency-and-side-effects`, `error-handling-as-design`, `debugging-discipline`, `refactoring-and-legacy`, `stress-testing`, and `boring-by-default`. Load only the reference(s) relevant to the task. `debugging-discipline` cross-links to `diagnosing-bugs`; `testing-with-discernment` and `refactoring-and-legacy` cross-link to `test-driven-development`; `stress-testing` is invoked by `dylan-dog` Premortem for materially risky plans.
- **Definition of DONE & closeout:** Authoritative 9-row evidence report (and 3-line pure doc/comment exception) live in `.agents/skills/verification-before-completion/SKILL.md`. Production deployment remains on **HOLD** unless separately authorized.
- **Local issue workflow:** `.agents/skills/to-issues/SKILL.md` creates evidence-backed issues in `.sixth-sense/issues/<feature-slug>/`; `.agents/skills/triage/SKILL.md` owns inbox/accepted/out-of-scope decisions. Use the 13-field YAML schema defined by `to-issues`. These are repository-local Markdown records; GitHub Issues and `gh` are not dependencies.
- **Parallel execution:** `.agents/skills/parallel-tdd/SKILL.md` is the only orchestration contract for Antigravity `invoke_subagent`, Git worktrees, atomic issue claims, bounded coverage rounds, and local integration. Default `--max 2`, hard cap 3. PostgreSQL integration tests must be serialized after worker claims are released or use a distinct verified `TEST_DATABASE_URL` identity per concurrent writer.
- **Agent platform and shell:** This repository's agent instructions are `AGENTS.md` plus the installed project-local skills. Execute repository automation with Windows PowerShell 5.1; do not assume `/zsl:*`, Claude-only command files, Bash, WSL, or Unix utilities. If Antigravity `invoke_subagent` is unavailable, run serially.
- **Parallel TDD shipping boundary:** Parallel runs use `--no-ship`; local commits and `--no-ff` wave merges into `feature/<feature-slug>` are allowed, but never push, create a remote PR, merge to `dev`/`main`, deploy, or lift production **HOLD** without separate authorization.
- **Repository-aware stack routing (`crossroad-stack`):**
  - `pg-go` Go backend & PostgreSQL migrations → `test-driven-development/references/go.md`
  - `pg-go/web/` → frozen vanilla HTML/CSS/JS local-dev shell (`embedded-web.md` + `.ux-profile.md`); no React/TS/Vite assumptions
  - `pg-react/` → separate sibling repo (React 19, TypeScript, Vite, TanStack Router, Vitest); apply `react.md` only when explicitly editing `pg-react/`

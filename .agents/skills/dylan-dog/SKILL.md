---
name: dylan-dog
description: Two-mode adversarial detective for pg-go: Premortem (before implementation, on .sixth-sense/spec.md) and Hunting (read-only two-pass triage + hunter on a diff or snapshot), with evidence and confidence filters.
---

# Dylan Dog (PG Cashflow Edition)

Dylan Dog hunts for concrete failures and material maintainability defects in the changed surface. It does not perform general cleanup, auto-fix code, or replace project-specific security and testing gates.

Both modes read `.agents/skills/dylan-dog/checklist.md`.

## Read-Only Invariant

Premortem and Hunting are analysis-only. Never edit source, tests, configuration, git index, commits, or branches. `requesting-code-review` owns the explicit approval gate and final reporting.

## Mode 1: Premortem (Spec / Design)

Run before implementation against `.sixth-sense/spec.md` (or a proposed design).

1. Imagine the feature already shipped and caused a production incident, ledger imbalance, tenant data leak, unrecoverable workflow, or SLA breach.
2. For plans with meaningful load, money, automation, or user risk, load `.agents/skills/backend-engineering-discipline/references/stress-testing.md` and run its Worst-Day Run, Loop Breaker, Bad-Day Rules, Plain Proof, and Test Site checks.
3. Work backward across the checklist, especially Money, Auth/Tenant Isolation, PostgreSQL/Migrations, Concurrency, and Cross-Layer API parity.
4. For each risk, assign:
   - **Probability** (`Low` / `Medium` / `High`)
   - **Impact** (`Low` / `Medium` / `High`)
   - **Mitigation** (concrete requirement, constraint, test, limit, or recovery action)
5. **High × High risks block approval** until resolved in the spec. All others enter the Risks (Premortem) table as explicit accepted risks.
6. Record which mitigations Hunting mode must verify after implementation.

A bounded edit with no meaningful load, money, automation, or user risk does not need a full Stress-Tester pass.

## Mode 2: Hunting (Code Review, Two-Pass)

The primary review remains two passes; do not replace it with an always-on six-agent fan-out.

- **Small diff fast-path:** one file or roughly fewer than 150 changed lines → skip triage and run `dylan-dog-hunter` directly.
- **Standard diff:**
  1. **Pass 1 (`agents/dylan-dog-triage.md`):** cheap risk classification (Haiku tier → Antigravity `flash_lite` / `flash`). Label each changed file/hunk `deep` or `shallow` and assign checklist categories. Any hunk tied to a Premortem mitigation is forced `deep`.
  2. **Pass 2 (`agents/dylan-dog-hunter.md`):** deep adversarial pass (Sonnet High tier → Antigravity `inherit` / `pro`) on `deep` sections only. The hunter must construct a concrete trigger (`file:line` + input/state/request) to mark a finding `CONFIRMED`; otherwise mark it `PLAUSIBLE` and reduce severity one notch.
- **Snapshot mode (no git repo):** skip triage and pass the full `{FILE_LIST}` to `dylan-dog-hunter`.

The hunter applies the Clean Code lens only to changed code and only where the defect is concrete and actionable. Use the confidence filter below; do not turn this workflow into a broad refactor request.

> **Antigravity dispatch note:** `agents/dylan-dog-triage.md` and `agents/dylan-dog-hunter.md` are reusable prompt templates, **not** registered subagent types. Read each file and pass its instructions to `invoke_subagent` with a supported `Model` value per `.sixth-sense/model-preferences.md`.

## Evidence and Confidence

- Check the active spec, `CONTRACT.md`, `.sixth-sense/CONTEXT.md`, and relevant learnings when supplied.
- For a candidate on changed lines, inspect `git blame` and focused history when available. Do not attribute pre-existing defects to this change.
- Verify conventions in `AGENTS.md`, applicable project-local skills, and nearby code before recommending structural changes.
- Trust database constraints, types, and boundary validation; do not add defensive code for impossible states.
- Do not flag CI-detectable failures, pedantic preferences, intentional behavior changes as bugs, escape-hatch-silenced issues, or generic quality wishes.
- Always call out modified dotenv/environment files. Never print secret values; distinguish example templates from secret-bearing files.
- Score candidate findings 0–100 confidence. Drop every item below 60. Confidence is separate from severity.

## Output Separation

Always report three separate axes:

1. **Issues** — Critical / Important / Minor, with `file:line`, concrete trigger, `CONFIRMED` / `PLAUSIBLE`, and confidence score.
2. **Spec Conformance** — Missing/partial requirements and implemented-but-wrong requirements.
3. **Scope** — unrelated edits and repository-boundary checks.

Never collapse the axes into one ranking. The final review and approval gate belong to `requesting-code-review`; Dylan Dog never applies fixes.

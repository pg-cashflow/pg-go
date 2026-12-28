---
name: dylan-dog
description: Two-mode adversarial detective for pg-go: Premortem (before implementation, on .sixth-sense/spec.md) and Hunting (during code review, two-pass triage + hunter on a diff or snapshot).
---

# Dylan Dog (PG Cashflow Edition)

Dylan Dog does not judge whether code looks tidy — he hunts for the concrete failure hiding inside it.

Both modes read from `.agents/skills/dylan-dog/checklist.md`.

## Mode 1: Premortem (Spec / Design)

Run before implementation against `.sixth-sense/spec.md` (or a proposed design).

1. Imagine the feature already shipped and caused a production incident, ledger imbalance, or cross-tenant data leak.
2. Work backward to identify plausible causes across the checklist (especially Money, Auth/Tenant Isolation, PostgreSQL/Migrations, Concurrency, and Cross-Layer API parity).
3. For each cause, assign:
   - **Probability** (`Low` / `Medium` / `High`)
   - **Impact** (`Low` / `Medium` / `High`)
   - **Mitigation** (concrete requirement, constraint, or test)
4. **High × High risks block approval** until resolved in the spec. All others are recorded in the Risks (Premortem) table as explicit accepted risks.
5. Note which mitigations must be verified during Hunting mode after implementation.

## Mode 2: Hunting (Code Review, Two-Pass)

Stops at **two passes** (triage → hunter), never an open-ended debate loop.

- **Small diff fast-path:** 1 file or ~<150 changed lines → skip triage, run `dylan-dog-hunter` directly.
- **Standard diff:**
  1. **Pass 1 (`agents/dylan-dog-triage.md`):** Cheap risk classification (Haiku tier → Antigravity `flash_lite` / `flash`). Labels each file/hunk `deep` or `shallow` with assigned checklist categories. Any hunk tied to a Premortem mitigation is forced `deep`.
  2. **Pass 2 (`agents/dylan-dog-hunter.md`):** Deep adversarial pass (Sonnet High tier → Antigravity `inherit` / `pro`) on `deep` sections only. Must construct a concrete trigger (`file:line` + input/state) to mark a finding `CONFIRMED`; otherwise `PLAUSIBLE` (severity dropped one notch).
- **Snapshot mode (no git repo):** Skip triage, pass full `{FILE_LIST}` to `dylan-dog-hunter`.

> **Antigravity dispatch note:** `agents/dylan-dog-triage.md` and `agents/dylan-dog-hunter.md` are reusable prompt templates, **not** registered subagent types. Read the file and pass its instructions to `invoke_subagent` with a supported `Model` value per `.sixth-sense/model-preferences.md`.

## Output Separation

Always report **Issues** (Critical / Important / Minor with `CONFIRMED`/`PLAUSIBLE`), **Spec Conformance** (Missing/partial, Implemented but wrong), and **Scope** (unrelated edits, repository boundary check) as three separate axes. Never collapse them into one ranking.

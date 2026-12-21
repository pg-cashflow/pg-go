# pg-go documentation index

Read this file first. Use short paths below for daily work.

## Start here

1. Copy [`.env.example`](../.env.example) to `.env`.
2. Read [project README](../README.md) for quick start.
3. Read [ARCHITECTURE.md](ARCHITECTURE.md) for system map.
4. Read [CODEBASE.md](CODEBASE.md) for package layout.
5. Read [DEBUGGING.md](DEBUGGING.md) when something fails.

## Architecture and API

| Document | Purpose |
| --- | --- |
| [ARCHITECTURE.md](ARCHITECTURE.md) | Modular monolith, invariants, flows, DB pools |
| [architecture/database-architecture-specification.md](architecture/database-architecture-specification.md) | Database architecture specification |
| [CODEBASE.md](CODEBASE.md) | Layers, naming, golden test spine |
| [CONTRACT.md](../CONTRACT.md) | HTTP API (Rev 8) |
| [modules/](modules/) | M1–M12 bounded contexts (journeys and gates) |
| [adr/README.md](adr/README.md) | Architecture decision records (active & superseded) |
| [reference/glossary.md](reference/glossary.md) | Domain glossary |

## Finance and compliance

| Document | Purpose |
| --- | --- |
| [finance/financial-invariants.md](finance/financial-invariants.md) | Governing financial invariants register |
| [finance/journal-entry-catalogue.md](finance/journal-entry-catalogue.md) | Double-entry journal catalogue |
| [finance_roi.md](finance_roi.md) | Finance and ROI overview |
| [compliance/](compliance/) | Aadhaar, DPDP, ledger controls, external dependencies |

## Engineering and delivery

| Document | Purpose |
| --- | --- |
| [engineering/engineering-flow.md](engineering/engineering-flow.md) | Evidence-driven engineering and acceptance flow |
| [engineering/requirements-traceability.md](engineering/requirements-traceability.md) | Requirements traceability matrix & remediation plan |
| [engineering/patchlog.md](engineering/patchlog.md) | Patch log |

## Audits

| Document | Purpose |
| --- | --- |
| [audits/AUDIT_AUTH_KYC_I18N_THEME.md](audits/AUDIT_AUTH_KYC_I18N_THEME.md) | Authoritative shared audit (auth, KYC, i18n, theme) |
| [audits/PG_Cashflow_End_to_End_Audit_2026-11-22.md](audits/PG_Cashflow_End_to_End_Audit_2026-11-22.md) | End-to-end audit report |
| [audits/archive/2026-09-15-security-audit.md](audits/archive/2026-09-15-security-audit.md) | Historical security audit |
| [audits/archive/baseline-inventory.md](audits/archive/baseline-inventory.md) | Historical baseline inventory (Gate 0–2) |
| [audits/archive/financial-invariants-verification.md](audits/archive/financial-invariants-verification.md) | Historical financial invariants verification report |

## Operations

| Document | Purpose |
| --- | --- |
| [runbooks/deploy_and_jobs.md](runbooks/deploy_and_jobs.md) | VPS deploy and job binaries |
| [runbooks/dispute_chargeback_runbook.md](runbooks/dispute_chargeback_runbook.md) | Gateway dispute response |

## Quality and production readiness

| Document | Purpose |
| --- | --- |
| [wayfinder/TEST_READINESS_SPECIFICATION.md](wayfinder/TEST_READINESS_SPECIFICATION.md) | Gates, ASD-STE100, Karpathy recipe |
| [wayfinder/map.md](wayfinder/map.md) | Money-handling readiness tracker (audit trail) |

Module deep dives use [modules/_TEMPLATE.md](modules/_TEMPLATE.md). `ARCHITECTURE.md` is the map; module files are the detail.

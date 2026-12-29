# Canonical ADR Pointer Index

`docs/adr/` is the single authoritative repository for Architecture Decision Records. This directory contains navigation only; do not store ADR bodies or start a second numbering sequence under `.10x/`.

## Canonical entry points

- [ADR index](../../docs/adr/README.md)
- [Architecture documentation](../../docs/ARCHITECTURE.md)

## Inventory discovered in the supplied snapshot

- 37 numbered ADR documents were present: `docs/adr/001` through `docs/adr/037`.
- Relevant subject areas include Cashfree/payment collection (ADR-006, ADR-008, ADR-009, ADR-031, ADR-034, ADR-037), KYC/identity (ADR-004, ADR-005, ADR-011, ADR-029), ledger controls (ADR-015, ADR-016, ADR-023, ADR-024), search (ADR-012–014), database roles/pools/replicas (ADR-017–020, ADR-030), CI/deployment (ADR-022, ADR-026, ADR-035), and delegated manager capabilities (ADR-032).
- KYC ADR index discrepancy discovered: the ADR-004 body says Superseded by ADR-005 and ADR-005 says it supersedes ADR-004, but `docs/adr/README.md` still lists ADR-004 as Accepted. The README Former ID table also reuses ADR-005 for an older owner-payment-proof/OCR item. Details are recorded in each KYC domain baseline. `docs/adr/` was not modified.

## New ADR rule

Create every new ADR body in `docs/adr/` using the next unused number after inspecting the actual target branch and `docs/adr/README.md`. The supplied archive is not a substitute for checking the current clone; `038` is only the next candidate suggested by this snapshot, not a reserved ID.

Update this pointer index and `docs/adr/README.md` in the same approved design change. Accepted ADRs are immutable; supersede them with a new ADR rather than editing history.

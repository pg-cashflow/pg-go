# Canonical ADR Pointer Index

`docs/adr/` is the single authoritative repository for Architecture Decision Records. This directory contains navigation only; do not store ADR bodies or start a second numbering sequence under `.10x/`.

## Canonical entry points

- [ADR index](../../docs/adr/README.md)
- [Architecture documentation](../../docs/ARCHITECTURE.md)

## Verified canonical ADR inventory (`div_dev`, 2026-12-29)

- 40 numbered ADR documents on `fix/adr040-split-login-roles` (off `div_dev@f3290ac`): `docs/adr/001` through `docs/adr/037` (baseline), `docs/adr/038-bulk-mark-paid-atomic-batch.md` (**Accepted**, feature `bulk-mark-paid`), plus `docs/adr/039-independent-auth-audit-spool.md` (**Accepted** — rev 7 finalized; architecture direction approved, implementation not yet authorized), plus `docs/adr/040-split-login-and-privilege-roles.md` (**Accepted** — separate `*_login` / `NOLOGIN` privilege roles).
- Relevant subject areas include Cashfree/payment collection (ADR-006, ADR-008, ADR-009, ADR-031, ADR-034, ADR-037, ADR-038), KYC/identity (ADR-004, ADR-005, ADR-011, ADR-029), ledger controls (ADR-015, ADR-016, ADR-023, ADR-024), search (ADR-012–014), database roles/pools/replicas (ADR-017–020, ADR-030), audit spool durability (ADR-039), CI/deployment (ADR-022, ADR-026, ADR-035), and delegated manager capabilities (ADR-032).
- Documentation-maintenance note (resolved): `docs/adr/README.md` now matches both ADR bodies by marking `ADR-004` as `Superseded by ADR-005` and annotating the historical `ADR-005` former-ID reuse (`superseded/2026-09-25-owner-payment-screenshot-proof.md`). Existing ADR-004/005 bodies remain untouched.

## New ADR rule

Create every new ADR body in `docs/adr/` using the next unused number after inspecting the actual target branch and `docs/adr/README.md`. `041` is the next unused number on `div_dev` after `ADR-039`; always re-verify the target branch before reserving it.

Update this pointer index and `docs/adr/README.md` in the same approved design change. Accepted ADRs are immutable; supersede them with a new ADR rather than editing history.

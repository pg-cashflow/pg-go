# Search — Cto Discovery

**Evidence status:** Accepted repository baseline (2026-12-29, verified on `div_dev` at `07cd5d6`). Repository facts accepted; `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness.

## Domain summary

Search is a local Go domain with lexical query fan-out, policy/type filtering, normalization/tokenization, result merging, and optional cache behavior.

## Observed evidence

- The search package is decomposed into service, repository, policy, tokenizer, normalization, merge, cache, and type definitions under `internal/search/`.
- `internal/search/service.go` documents an 800 ms overall search budget, caps the requested global limit at 50, and returns partial results when an entity query times out.
- `internal/search/repository.go` and `internal/search/service.go` state that the implementation is lexical-only and that vector/hybrid search is disabled, consistent with canonical ADR-012.
- ADR-012 records PostgreSQL full-text/trigram search and removal of vector/RRF design; ADRs 013–014 record fan-out/merge/latency and search optimization/paging context.
- Role-based allowed entity types and per-type caps are implemented in policy/service paths.

## Role-specific interpretation

[ROLE GUIDANCE] Portfolio lens: identify why this domain matters to the rent/property operations product, what existing investments already cover, the cost of failure, and which questions need business-owner confirmation. Do not turn observed code into a new strategy decision.

- [ROLE GUIDANCE] Read the canonical search ADR bodies before changing search behavior.
- [ROLE GUIDANCE] Keep search-result visibility scoped to the caller and property/tenant context.
- [ROLE GUIDANCE] Do not re-enable vector/hybrid search or add an external search service without a new product/architecture decision and canonical ADR.

## Unknowns and verification required

- [UNKNOWN] Production search QPS, cache hit rate, p95/p99 latency, table sizes, and query plans are not supplied by this archive.

## Source anchors

- `internal/search/`
- `docs/adr/012-search-v2-postgres.md`
- `docs/adr/013-search-fanout-merge-observability.md`
- `docs/adr/014-search-v2-optimizations.md`

## Confirmation rule

Observed repository facts were verified against live `div_dev` source and accepted on 2026-12-29 (Commit 4). `[ROLE GUIDANCE]` and `[UNKNOWN]` operational items remain distinct and open. Acceptance of repository facts does not constitute architectural approval or release readiness; resolve any future disagreement by inspecting current source and recording an explicit update.

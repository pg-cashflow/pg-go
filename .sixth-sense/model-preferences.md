# Sixth Sense Model Preferences (pg-go)

# Correctness and security take priority over minimizing model calls.
# Opus is reserved for second opinions, novel design judgment, and round-5 escalation — never routine dispatch.

opus-review: true
opus-routing: true
haiku-batching: true
default-effort: medium

## Tier Mapping

| Tier | Model | Effort | Use |
|------|-------|--------|-----|
| `haiku-batch` | Haiku | — | Mechanical single-file batches |
| `dylan-dog-triage` | Haiku | — | Cheap risk classification on diffs |
| `sonnet-low` | Sonnet | Low | Simple, well-defined tasks |
| `sonnet-medium` | Sonnet | Medium | Business logic, targeted refactors (default) |
| `sonnet-high` | Sonnet | High | Complex multi-file logic, security/DB work |
| `dylan-dog-hunter` | Sonnet | High | Adversarial edge-case pass on `deep` hunks |
| `opus-high` | Opus | High | Novel design/architecture or round-5 fix-loop escalation |
| `opus-review` | Opus | High | Read-only second opinion on finished specs and code reviews |

## Antigravity Runtime Mapping

Semantic tiers above are preserved for cross-tool portability. In Antigravity, `invoke_subagent` accepts only `inherit`, `flash_lite`, `flash`, or `pro` (plus session-specific Gemini variants) — **not** literal `haiku`, `sonnet`, or `opus`.

| Sixth Sense tier | Antigravity `invoke_subagent` `Model` |
|------------------|---------------------------------------|
| Haiku (`haiku-batch`, `dylan-dog-triage`) | `flash_lite` / `flash` |
| Sonnet (`sonnet-low/medium/high`, `dylan-dog-hunter`) | `inherit` / `pro` |
| Opus (`opus-high`, `opus-review`) | `pro` |

- `opus-review: true` and `opus-routing: true` remain semantic workflow policies.
- Antigravity's `pro` is a runtime mapping, **not a guarantee of Claude Opus equivalence**.
- `.agents/skills/dylan-dog/agents/dylan-dog-triage.md` and `dylan-dog-hunter.md` are **reusable prompt templates**, not independently registered Antigravity subagent types. Read the template and pass it in `invoke_subagent`'s `Prompt` using a supported `Model` value.

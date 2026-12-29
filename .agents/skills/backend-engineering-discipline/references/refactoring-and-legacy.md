# Refactoring and Legacy Code (Fowler + Feathers)

Use this reference when changing existing code whose behavior is relied upon, poorly understood, weakly tested, or difficult to modify safely.

## Primary Rule

Legacy work starts with control, not cleanup, rewrite, or elegance. Preserve observable behavior and make the next small change safer.

## Behavior-Preserving Refactoring

- Separate behavior changes, schema changes, redesign, and cleanup where practical. Do not hide a feature inside a broad refactor.
- Work in small buildable, testable, reviewable steps. Stop when the code is clearer and further cleanup would be speculative.
- Get a safety net first. If trustworthy tests do not exist, characterize current behavior before restructuring it — including awkward behavior consumers may rely on.
- Refactor the smell that blocks the current change, not every smell nearby.
- Prefer simple named transformations: rename, extract, inline, move, split phases, encapsulate mutation, decompose conditionals, and remove duplication.
- Put behavior, state, validation, and invariants with the concept that owns them. Avoid vague utility modules, pass-through layers, and just-in-case abstractions.
- Keep mutation and call contracts clear. Avoid boolean flags that select unrelated modes, parameter reassignment, public mutable state, unnecessary setters, and hidden side effects.
- When the same edit appears for a third time, consider centralizing ownership instead of continuing to copy it. Do not abstract before a real repetition or second caller exists.

## Legacy Change Loop

For code without trustworthy tests, use this sequence:

1. **Find the change point:** identify the method, package, SQL operation, handler, or job that must change.
2. **Find an observation point:** determine how the existing behavior can be observed by a test, command, trace, or controlled integration harness.
3. **Create or exploit a seam:** find the narrowest boundary where the real behavior can be exercised.
4. **Break one blocking dependency:** isolate only the clock, filesystem, network, global, static, framework, random source, or deep object graph that prevents feedback.
5. **Characterize:** write a test that records existing behavior before changing it.
6. **Change locally:** make one semantic or structural change, run the focused test, then refactor only what the new change requires.

Use the smallest safe move available: sprout a new path beside old code, wrap a dependency, parameterize a value, inject a narrow interface, extract a function, or override behavior at an existing seam. Do not leave test-only wrappers, globals, hidden dependencies, subclass tricks, or link/preprocessor tricks without a cleanup plan.

## When to Create a Seam

Create a seam only when a real dependency blocks a meaningful test or safe separation. The seam must preserve the production call path and make the failure observable. Do not test a private helper merely because it is easy to reach when the defect requires multiple callers, transaction behavior, or concurrency.

If no correct seam exists, document the limitation. Do not claim that a shallow test proves the original behavior. Link the missing seam to the `diagnosing-bugs` regression-seam check and create a bounded architecture follow-up after the immediate fix is safe.

## Trigger Rules

Load this reference when:

- behavior is unclear or current tests are too weak to protect a structural change;
- a feature is awkward to add because responsibilities or ownership are tangled;
- constructors, globals, I/O, clocks, randomness, frameworks, or deep object graphs block test feedback;
- a large method or class defeats local reasoning;
- a rewrite or broad cleanup feels tempting;
- a patch mixes behavior changes with broad code motion.

## Final Checklist

- [ ] Existing behavior was characterized where it was uncertain.
- [ ] The safety net exercises a meaningful public or domain boundary.
- [ ] Only the dependency blocking feedback was isolated.
- [ ] The patch changes one kind of thing at a time where practical.
- [ ] Every transformation is small and verified.
- [ ] No temporary seam, wrapper, global, or hidden dependency remains without a stated plan.
- [ ] No speculative abstraction, drive-by cleanup, or behavior change is disguised as refactoring.

## Sixth Sense Links

- `test-driven-development/SKILL.md` owns the vertical Red-Green-Refactor loop and behavioral test policy.
- `diagnosing-bugs/SKILL.md` owns the exact reproduction loop and regression-seam decision.
- `requesting-code-review/SKILL.md` checks changed-line maintainability without authorizing cleanup edits.

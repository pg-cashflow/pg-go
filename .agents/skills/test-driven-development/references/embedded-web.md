# TDD Reference: Embedded Web Shell (`pg-go/web/`)

`pg-go/web/` is the **frozen operator shell** for local development only (`web/README.md`). Canonical UI is the sibling `pg-react/` repo.

## Stack Reality

- Vanilla HTML (`index.html`), CSS (`styles.css`), JavaScript (`app.js`), service worker (`sw.js`), `manifest.json`.
- Embedded via `web/embed.go` and served by `web/handler.go`.
- **No React, JSX, TypeScript, Vite, or Vitest** inside `pg-go/web/`.

## Rules

1. Do **not** add new product features to `pg-go/web/` unless the user explicitly asks to change the frozen local-dev shell.
2. Read `.ux-profile.md` before changing any layout, color, typography, spacing, overlay, form, motion, or microcopy.
3. Preserve security: escape untrusted strings (no raw `innerHTML` with user/API data), keep bearer tokens handled cleanly, never hardcode secrets.
4. Respect API contract: integer paise converted only for display, read `{ error, code }` envelopes per `CONTRACT.md`.
5. Keep edits minimal and verify manually in a browser at `375px` and `1280px` viewports (no automated Vitest suite exists in `pg-go/web/`).

# Caesium UI

This package contains the embedded React operator UI that is built into the Caesium Go binary.

## Stack

- React 19 + TypeScript
- Vite
- Tailwind CSS 4 via the Vite plugin + shadcn/ui primitives. Theme tokens, source paths, and the class-based dark variant live in `src/index.css`.
- TanStack Query + TanStack Router
- React Flow for DAG rendering
- Recharts for stats visualizations
- xterm.js for task log rendering
- Vitest + Testing Library for component tests
- Playwright for browser E2E

## Routes

The UI is served from `/` by the Go API and currently includes:

- `/jobs`
- `/jobs/:jobId`
- `/jobs/:jobId/runs` (the deterministic destination for a run detail's **All runs** link)
- `/jobs/:jobId/runs/:runId`
- `/stats`
- `/triggers`
- `/atoms`
- `/jobdefs`
- `/system`
- `/system/logs`
- `/system/database`

## Development

Install dependencies:

```bash
cd ui
npm ci
```

Run the Vite dev server:

```bash
npm run dev
```

By default Vite proxies `/v1` requests to `http://localhost:8080`, so the usual workflow is:

```bash
just run
cd ui
npm run dev
```

## Build and Embedding

The production UI is embedded into the Go binary:

- `build/Dockerfile` runs `npm ci && npm run build` inside `ui/`.
- The generated `ui/dist/` bundle is embedded through [embed.go](embed.go).
- [api/ui.go](../api/ui.go) serves the embedded assets and falls back to `index.html` for SPA routes.

For local production-style verification:

```bash
cd ui
npm run build
npm run preview
```

## Tests

Unit and component tests:

```bash
cd ui
npm test
```

Current frontend coverage includes:

- API client and SSE client behavior
- Stats page rendering
- Database console utilities
- Task detail panel resize behavior
- Task node rendering states
- Job DAG layout/status/edge mapping
- Future cron countdowns, exact UTC next-fire timestamps, and cache-expiry labels
- Effective cache-policy labels for inherited and task-level settings

Browser E2E:

```bash
just ui-e2e
```

`just ui-e2e` starts a real Caesium server with the embedded UI, installs Chromium if needed, and runs Playwright against the operator flow.

### Responsive operator console

Below the `lg` breakpoint, the fixed sidebar becomes a Radix focus-trapped navigation drawer. It closes on navigation, Escape, browser history, and a resize back to desktop; the menu trigger receives focus after a phone-sized close and desktop navigation receives focus after a resize. The command palette becomes an icon button at small widths so every header control remains reachable.

Jobs keeps its operational columns in a deliberately horizontal scroll region on narrow displays, while page content and System cards stack without widening the main viewport. The live mobile coverage drives Jobs, a run detail and task log panel, System, navigation, and Trigger Job at phone, tablet, and desktop widths:

```bash
cd ui
npm run test:e2e -- --project=default mobile-console.spec.ts
```

## Notes

- The UI depends on real REST and SSE endpoints; it is not a standalone mock frontend.
- Some operator tools are env-gated on the backend:
  - `CAESIUM_LOG_CONSOLE_ENABLED`
  - `CAESIUM_DATABASE_CONSOLE_ENABLED`
- Bundle budget enforcement runs as part of `npm run build:ci` and `just ui-test`.

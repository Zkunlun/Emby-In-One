# Vendored panel assets

The admin panel loads **nothing** from a third-party origin. Everything it needs is
in this directory (plus `public/admin.html` and `public/admin.js`), which allows
`internal/backend/middleware.go`'s `adminPanelCSP` to enforce strict zero-inline
self-hosted policies (`script-src 'self'; style-src 'self'; font-src 'self'`) with
no `'unsafe-eval'`, no `'unsafe-inline'`, and no remote origins.

| File | Source | Purpose |
| --- | --- | --- |
| `panel.css` | Built from `web/` (Vite + Tailwind CSS) | Compiled admin panel stylesheet |
| `favicon.svg` | Owned by this repo (`web/public/`) | Stacked-layers brand favicon |
| `inter.css` | Self-hosted `@font-face` | Loads `inter-latin.woff2` |
| `inter-latin.woff2` | Inter v20 (SIL OFL 1.1) | Variable Latin font subset (300–700) |

These files are embedded into the Go binary via `public/embed.go`, so running the
panel never requires Node or disk files at runtime.

## Regenerating

```bash
npm run build:panel     # Builds web/ -> public/admin.html, public/admin.js, public/vendor/panel.css, public/vendor/favicon.svg
npm run test:panel      # Runs phase8-admin-ui-contract.test.cjs
```

Always commit the generated `public/` artifacts alongside `web/` changes so Go,
Docker, and cross-arch Release builds stay completely Node-free. CI verifies
that committed artifacts match `web/` sources.

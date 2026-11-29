# Project Instructions

- This is a native macOS menu bar app written in Swift/AppKit. The web app and project discovery are a Go server in `server/`, which the macOS app bundles and which is also the Windows app (with a tray icon).
- Keep the app dependency-free unless a dependency is clearly justified.
- Before making changes, check `docs/implementation-notes.md` for current behavior and assumptions.
- When making implementation changes, update `docs/implementation-notes.md` before committing if the behavior or architecture changes.
- Prefer small, direct changes over broad abstractions.

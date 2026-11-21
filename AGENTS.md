# Instructions for coding agents

The canonical instructions for any coding agent (Claude Code, Codex, Cursor, etc.) are in [`CLAUDE.md`](CLAUDE.md). Read it first.

Short version:

- Run `make check` before claiming a task is done.
- Respect the dependency rule `domain ← ports ← app ← adapters ← cmd` (enforced by `internal/archtest`).
- All provider calls go through ports and `Pipeline.cached`.
- Review against [`docs/review/checklist.md`](docs/review/checklist.md) and report findings in the format defined there.

---
description: Draft a new ADR from the template
argument-hint: "<short title>"
---

Create a new ADR for: $ARGUMENTS

1. Find the highest number in `docs/adr/` and use the next one, zero-padded to 4 digits.
2. Copy `docs/adr/0000-template.md` to `docs/adr/NNNN-<kebab-title>.md` and fill it in, in Russian, based on the current conversation and code. Status: «предложено».
3. List at least two real alternatives with honest trade-offs.
4. If the decision changes layers or rules, update `docs/architecture.md` and `CLAUDE.md` in the same change.
5. Show the ADR and ask the user to confirm before changing the status to «принято».

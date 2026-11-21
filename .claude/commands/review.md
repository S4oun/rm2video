---
description: Review the current branch (or a given path) against the RM2Video checklist
argument-hint: "[path]"
---

Use the `rm2v-reviewer` subagent to review $ARGUMENTS (if empty: the current branch against `main`).

Return the subagent's report unchanged. After it, add one line: the single most important thing to fix first, or "Нечего исправлять" if there are no blocker or major findings.

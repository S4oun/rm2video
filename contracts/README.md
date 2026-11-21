# Contracts

JSON Schemas for the data that crosses a process boundary: Go services ⇄ Python ML workers ⇄ LLM outputs ⇄ the review UI.

| Schema | Go type | Produced by | Consumed by |
|---|---|---|---|
| `story_bible.schema.json` | `domain.StoryBible` | StoryAnalyzer (LLM) | every generation step, editor UI |
| `scenes.schema.json` | `[]domain.Scene` | Screenwriter (LLM) | renderer, review UI, Python workers |
| `tts_request.schema.json` | `qwentts.Request` | Qwen TTS adapter (`internal/adapters/qwentts`) | local TTS worker (`workers/ml`) |

## Rules

1. **A schema change and the matching Go struct change land in the same PR.** `contracts_test.go` decodes every file in `examples/` into the Go types with unknown fields rejected, and the Python tests validate the same files against the schemas. Drift on either side fails CI.
2. **LLM output is validated against the schema before it reaches the domain.** A model that returns an invalid shot list gets retried with the validation error, not passed through.
3. **Breaking changes** (renamed or removed field, narrowed enum) need an ADR and a version bump in `$id`.

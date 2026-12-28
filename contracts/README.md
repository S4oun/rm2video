# Contracts

JSON Schemas for the data that crosses a process boundary: Go services ⇄ Python ML workers ⇄ LLM outputs ⇄ the review UI.

| Schema | Go type | Produced by | Consumed by |
|---|---|---|---|
| `story_bible.schema.json` | `domain.StoryBible` | StoryAnalyzer (LLM) | every generation step, editor UI |
| `scenes.schema.json` | `[]domain.Scene` | Screenwriter (LLM) | renderer, review UI, Python workers |
| `character_bible.schema.json` | `domain.CharacterBible` | MangaStoryboarder, pass A (LLM) | manga panels, review sheet |
| `manga_chapter.schema.json` | `domain.MangaChapter` | MangaStoryboarder, pass B (LLM) | continuity linter, manga panels, PageComposer |
| `tts_request.schema.json` | `qwentts.Request` | Qwen TTS adapter (`internal/adapters/qwentts`) | local TTS worker (`workers/ml`) |

## Rules

1. **A schema change and the matching Go struct change land in the same PR.** `contracts_test.go` decodes every file in `examples/` into the Go types with unknown fields rejected, and the Python tests validate the same files against the schemas. Drift on either side fails CI.
2. **LLM output is validated against the schema before it reaches the domain.** A model that returns an invalid shot list gets retried with the validation error, not passed through. Go embeds these files through `contracts.go` (package `rm2video/contracts`), so `internal/adapters/anthropic` validates against exactly what is here. Its validator supports only the keywords the schemas use today and refuses to compile a schema with any other keyword: adding one means extending `internal/adapters/anthropic/schema.go` in the same PR. A schema change also changes the adapter's cache key, so old LLM results are not reused.
3. **Breaking changes** (renamed or removed field, narrowed enum) need an ADR and a version bump in `$id`.

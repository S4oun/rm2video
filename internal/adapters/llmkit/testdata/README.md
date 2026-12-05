# Canned model outputs

Text bodies the fake transports of the LLM backends wrap into provider
responses: Messages API in `anthropic`, Chat Completions in `grok`. They are
written by hand, not recorded from a live API: tests never call one and
never need a key.
All of them describe `testdata/demo.txt`, our own demo chapter. Tests derive
further cases from them (another tier, a newer version) in code.

| File | What it is |
|---|---|
| `bible_ok.json` | Valid Story Bible for the demo chapter |
| `bible_bad.json` | Fails the schema: no `appearance`, an extra `age` field |
| `scenes_ok.json` | Valid scenes for the demo chapter against `bible_ok.json` |
| `scenes_unknown_char.json` | Passes the schema, fails the domain: shot refers to `char-3` |

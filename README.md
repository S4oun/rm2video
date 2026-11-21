# RM2Video

Сервис, который превращает ранобе и мангу в видео: текст или страницы → Story Bible → сценарий → shot list → ключевые кадры → анимация → озвучка → сборка.

Сейчас в репозитории фаза 0: рабочее ядро на фейковых провайдерах. Пайплайн проходит целиком, считает стоимость и кэширует генерации. Видео он пока не делает. Картинки (keyframe и листы персонажей) можно рисовать на своей видеокарте через локальный ComfyUI, флаг `-image comfyui`, см. [docs/comfyui.md](docs/comfyui.md).

## Быстрый старт

```bash
make check   # линтеры и тесты, то же, что в CI
make demo    # прогон демо-главы, результат в ./out
make demo    # второй прогон: spent_usd = 0, всё из кэша
```

Нужны Go 1.24+, Python 3.11+, `golangci-lint` v2, `ruff`. Для Python-тестов: `pip install -e "workers/ml[dev]"`.

## Структура

```
cmd/rm2v/              CLI, composition root
internal/
  domain/              модель и инварианты (Project, StoryBible, Scene, Shot)
  ports/               интерфейсы к внешнему миру
  app/                 пайплайн, кэш генераций, Ledger, роутер провайдеров
  ingest/              разбор исходников (пока: нарезка ранобе на главы)
  adapters/
    fake/              офлайн-реализации всех генеративных портов
    fsstore/           хранилище ассетов и проектов на диске
    comfyui/           keyframe и листы персонажей на локальном ComfyUI
  archtest/            тест правила зависимостей между слоями
contracts/             JSON Schema + примеры (Go ⇄ Python ⇄ LLM)
workers/ml/            Python: порядок чтения панелей, валидация контрактов
docs/
  architecture.md      слои, пайплайн, статусы кадра
  roadmap.md           план по фазам и критерии готовности
  adr/                 архитектурные решения
  review/              чеклист и процесс ревью для человека и агента
.claude/               агент-ревьюер, команды /review и /adr
```

## Как устроено ревью

Чеклист один для человека и агента: [docs/review/checklist.md](docs/review/checklist.md). Процесс: [docs/review/process.md](docs/review/process.md).

- Локально в Claude Code: `/review`.
- В PR: workflow `agent-review` пишет отчёт комментарием (нужен секрет `ANTHROPIC_API_KEY`).
- Механические правила проверяет CI, включая правило зависимостей между слоями и синхронность контрактов.
- Решение о мерже принимает человек.

## Работа с Claude Code

Правила для агента — в [CLAUDE.md](CLAUDE.md). Типичный цикл: задача → план с перечнем слоёв → код с тестами → `make check` → `/review` → PR по шаблону.

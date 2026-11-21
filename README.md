# RM2Video

Сервис, который превращает ранобе и мангу в видео: текст или страницы → Story Bible → сценарий → shot list → озвучка → ключевые кадры → анимация → сборка.

Сейчас в репозитории фаза 0: рабочее ядро на фейковых провайдерах. Пайплайн проходит целиком, считает стоимость и кэширует генерации, но картинок и видео пока не делает.

## Быстрый старт

```bash
make check   # линтеры и тесты, то же, что в CI
make demo    # прогон демо-главы, результат в ./out
make demo    # второй прогон: spent_usd = 0, всё из кэша
```

Нужны Go 1.24+, Python 3.11+, `golangci-lint` v2, `ruff`. Для Python-тестов: `pip install -e "workers/ml[dev]"`.

### Озвучка

По умолчанию озвучку делает фейк (`-tts fake`), сеть не нужна. Настоящая озвучка ([ADR-0009](docs/adr/0009-local-tts.md)):

```bash
# локально, Qwen3-TTS на NVIDIA GPU
# torch с CUDA ставится до остального, на Windows обычный PyPI даёт сборку только для CPU:
# https://pytorch.org/get-started/locally/ (например, --index-url https://download.pytorch.org/whl/cu128)
pip install -e "workers/ml[tts]"     # именно -e: воркер читает схему контракта из рабочей копии
python -m rm2v_ml.tts_server --device cuda:0 --port 8090
go run ./cmd/rm2v -in chapter.txt -rights own -tts qwen -voices voices.json

# опционально, ElevenLabs: ключ из окружения, голос каждому говорящему в voices.json
ELEVENLABS_API_KEY=... go run ./cmd/rm2v -in chapter.txt -rights own -tts elevenlabs -voices voices.json
```

Голоса назначает владелец проекта в `voices.json`: `{"narrator": "<голос>", "characters": {"char-1": "<голос>"}}`. Id персонажей берутся из `story_bible` в `out/projects/<id>/project.json` после первого запуска. Qwen озвучивает неназначенных своими голосами по умолчанию, ElevenLabs требует голос для каждого.

Флаг `-target-sec` (по умолчанию 60) задаёт целевую длину ролика. Если озвученная глава длиннее больше чем на 10%, запуск останавливается до картинок.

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
    qwentts/           озвучка через локальный Qwen3-TTS-воркер
    elevenlabs/        озвучка через ElevenLabs (опционально)
    ttskit/            общее для TTS: длина WAV, голоса, ретраи
  archtest/            тест правила зависимостей между слоями
contracts/             JSON Schema + примеры (Go ⇄ Python ⇄ LLM)
workers/ml/            Python: TTS-воркер, порядок чтения панелей, валидация контрактов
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
- В PR: workflow `agent-review` пишет отчёт комментарием, если задан секрет `ANTHROPIC_API_KEY`. Без секрета ревью пропускается.
- Механические правила проверяет CI, включая правило зависимостей между слоями и синхронность контрактов.
- Решение о мерже принимает человек.

## Работа с Claude Code

Правила для агента — в [CLAUDE.md](CLAUDE.md). Типичный цикл: задача → план с перечнем слоёв → код с тестами → `make check` → `/review` → PR по шаблону.

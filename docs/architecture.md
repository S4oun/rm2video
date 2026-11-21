# Архитектура RM2Video

## Слои

Гексагональная архитектура (ports & adapters), см. [ADR-0001](adr/0001-hexagonal-architecture.md).

```mermaid
flowchart LR
  cmd["cmd/*<br/>composition root"] --> adapters
  cmd --> app
  adapters["internal/adapters/*<br/>fake, fsstore, comfyui, (seedance, kling, s3, postgres…)"] --> ports
  app["internal/app<br/>use cases, кэш, учёт стоимости, роутинг"] --> ports
  ports["internal/ports<br/>интерфейсы"] --> domain
  app --> domain
  adapters --> domain
  ingest["internal/ingest<br/>разбор исходников"] --> domain
  domain["internal/domain<br/>модель и инварианты"]
```

| Слой | Что лежит | Может импортировать |
|---|---|---|
| `domain` | Project, права на исходник, StoryBible, Scene, Shot, статусы, уровни рендера, валидация | только stdlib |
| `ports` | Интерфейсы: StoryAnalyzer, Screenwriter, ImageGenerator, VideoProvider, SpeechSynth, AssetStore, ProjectRepository | `domain` |
| `app` | Pipeline, кэш генераций, Ledger, VideoRouter | `domain`, `ports` |
| `ingest` | Нарезка ранобе на главы (позже — CBZ/PDF манги) | `domain` |
| `adapters` | Реализации портов | `domain`, `ports` |
| `cmd` | Сборка зависимостей, CLI/API | всё |

Правило проверяет `internal/archtest`: нарушение ломает `make check`.

## Пайплайн главы

```mermaid
flowchart TD
  A[Глава] --> P{Проект валиден,<br/>права заявлены?}
  P -- нет --> X
  P -- да --> B[StoryAnalyzer → Story Bible]
  B --> C{Bible валидна?}
  C -- нет --> X[ошибка]
  C -- да --> D[Screenwriter → сцены и кадры]
  D --> E{Кадры ссылаются на Bible?}
  E -- нет --> X
  E -- да --> S[Лист для каждого персонажа<br/>из кадров T1–T3]
  S --> F[Для каждого кадра]
  F --> G{Уровень}
  G -- T0 --> H[Панель манги]
  G -- T1–T3 --> I[Keyframe через ImageGenerator<br/>с листами персонажей]
  H --> J{T2/T3?}
  I --> J
  J -- да --> K[VideoRouter → VideoProvider]
  J -- нет --> L[TTS по репликам]
  K --> L
  L --> M[Сохранить сцены и Ledger]
```

Проект валидируется до первого обращения к провайдеру. У проекта должно быть заявлено основание, по которому исходник можно адаптировать: `Project.Rights` = `own`, `licensed` или `public_domain`. Значения по умолчанию нет, в CLI это обязательный флаг `-rights`. Без него запуск завершается с `ErrRightsRequired`, и текст не уходит даже в StoryAnalyzer ([ADR-0007](adr/0007-project-rights.md)).

Каждая генерация проходит через `Pipeline.cached`:

- ключ = `шаг/sha256(входы, влияющие на результат)`;
- если ключ есть в AssetStore, провайдер не вызывается, а в Ledger пишется запись `cached: true`;
- если нет — спрашиваем у провайдера оценку (`Estimate*`) и резервируем её в бюджете запуска. Если резерв не помещается в `Pipeline.MaxUSD`, провайдер не вызывается и запуск останавливается с `ErrBudgetExceeded` ([ADR-0006](adr/0006-run-budget.md));
- если помещается — генерируем, записываем фактическую стоимость, атомарно сохраняем.

Генерация, которая не относится к кадру, учитывается на свою цель. Пример — лист персонажа: в Ledger у такой записи заполнен `character_id`, а не `shot_id`.

Лимит действует на один запуск, режима «без лимита» нет. Попадания в кэш бесплатны. Поэтому запуск, остановленный по лимиту, можно повторить с большим лимитом: заплатим только за то, что ещё не сгенерировано.

Отсюда два свойства, на которые опирается продукт: повторный запуск ничего не стоит (тест `TestRunChapterIsIdempotent`), а у каждого цента есть привязка к кадру или, для листа персонажа, к персонажу. Пока Ledger живёт только в памяти запуска; на диск его сохраняет задача 0.12.

## Листы персонажей

Перед кадрами пайплайн рисует лист для каждого персонажа, который встречается хотя бы в одном кадре T1–T3. Лист рисуется по `Appearance` и стилю проекта, сохраняется как ассет `ref_image` и записывается в `Character.RefImages`. Каждый keyframe рисуется в формате проекта (`Project.Aspect`, по умолчанию 9:16; формат входит в ключ) и получает байты листов своих персонажей в `KeyframeRequest.References`, и их хэши входят в ключ keyframe. Поэтому новая внешность перерисовывает ровно кадры этого персонажа. Референсы, загруженные пользователем, приоритетнее, и лист для такого персонажа не рисуется ([ADR-0008](adr/0008-character-sheets-local-images.md)).

Имя image-провайдера (`ImageGenerator.Name()`) входит в ключи листа и keyframe, как имя видеопровайдера в ключ анимации. По умолчанию работает фейк. `-image comfyui` рисует на локальном ComfyUI бесплатно ([настройка](comfyui.md)).

## Статусы кадра

```mermaid
stateDiagram-v2
  [*] --> planned
  planned --> keyframed
  planned --> voiced
  keyframed --> animated
  keyframed --> voiced
  animated --> voiced
  voiced --> approved
  keyframed --> rejected
  animated --> rejected
  voiced --> rejected
  approved --> rejected
  rejected --> planned
```

`rejected → planned` — путь перегенерации из ревью. При этом переходе растёт счётчик дублей `Shot.Take` и сбрасываются сгенерированные ассеты. `Take` входит в ключ кэша, поэтому новый дубль действительно генерируется заново.

## Где что будет жить дальше

| Фаза | Что добавляется | Куда |
|---|---|---|
| 0 | Реальные LLM и TTS вместо фейков; image — локальный ComfyUI (облачный позже) | `internal/adapters/<provider>`, `internal/adapters/comfyui` |
| 0 | Сборка видео через ffmpeg | новый порт `Assembler` + `internal/adapters/ffmpeg` |
| 1 | Манга: панели, OCR, T0 | `workers/ml` + порт `PanelExtractor` |
| 2 | I2V-провайдеры, проверка консистентности | `internal/adapters/{seedance,kling,…}`, `workers/ml` |
| 2 | Temporal вместо in-process пайплайна | см. [ADR-0002](adr/0002-in-process-pipeline-first.md) |
| 3 | HTTP API, ревью-редактор, Postgres, S3 | `cmd/api`, `internal/adapters/{postgres,s3}` |

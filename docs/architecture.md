# Архитектура RM2Video

## Слои

Гексагональная архитектура (ports & adapters), см. [ADR-0001](adr/0001-hexagonal-architecture.md).

```mermaid
flowchart LR
  cmd["cmd/*<br/>composition root"] --> adapters
  cmd --> app
  adapters["internal/adapters/*<br/>fake, fsstore, anthropic, (seedance, kling, s3, postgres…)"] --> ports
  adapters --> contracts["contracts<br/>JSON Schema, go:embed"]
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
| `ports` | Интерфейсы: StoryAnalyzer, Screenwriter, ImageGenerator, VideoProvider, SpeechSynth, AssetStore, ProjectRepository, RunJournal, Clock | `domain` |
| `app` | Pipeline, кэш генераций, Ledger, журнал запусков, VideoRouter | `domain`, `ports` |
| `ingest` | Нарезка ранобе на главы (позже — CBZ/PDF манги) | `domain` |
| `adapters` | Реализации портов | `domain`, `ports`, `contracts` |
| `contracts` | JSON Schema контрактов, встроенные в Go через `go:embed` ([ADR-0008](adr/0008-llm-adapters.md)) | ничего внутреннего |
| `cmd` | Сборка зависимостей, CLI/API | всё |

Правило проверяет `internal/archtest`: нарушение ломает `make check`.

## Пайплайн главы

```mermaid
flowchart TD
  A[Глава] --> P{Проект валиден,<br/>права заявлены?}
  P -- нет --> X
  P -- да --> R[Запись о запуске в журнал]
  R --> B[StoryAnalyzer → Story Bible]
  B --> C{Bible валидна?}
  C -- нет --> X[ошибка]
  C -- да --> D[Screenwriter → сцены и кадры]
  D --> E{Кадры ссылаются на Bible?}
  E -- нет --> X
  E -- да --> F[Для каждого кадра]
  F --> G{Уровень}
  G -- T0 --> H[Панель манги]
  G -- T1–T3 --> I[Keyframe через ImageGenerator]
  H --> J{T2/T3?}
  I --> J
  J -- да --> K[VideoRouter → VideoProvider]
  J -- нет --> L[TTS по репликам]
  K --> L
  L --> M[Стоимость кадров из Ledger,<br/>сохранить проект и сцены]
  M --> N[Исход и Ledger в запись о запуске]
```

Проект валидируется до первого обращения к провайдеру. У проекта должно быть заявлено основание, по которому исходник можно адаптировать: `Project.Rights` = `own`, `licensed` или `public_domain`. Значения по умолчанию нет, в CLI это обязательный флаг `-rights`. Без него запуск завершается с `ErrRightsRequired`, и текст не уходит даже в StoryAnalyzer ([ADR-0007](adr/0007-project-rights.md)).

Каждый запуск, прошедший валидацию, оставляет запись в журнале (`ports.RunJournal`, в `fsstore` это `projects/<id>/runs/run-NNNNNN.json`) до первого обращения к провайдеру: проект, глава, основание прав, лимит, время начала. После каждого оплаченного вызова в запись сохраняется текущий Ledger, по завершении — исход (`succeeded`, `budget_exceeded`, `canceled`, `failed`), потраченное и время конца. Запуск, который упал вместе с процессом, остаётся в журнале с исходом `unfinished`. Журнал только дополняется, `project.json` он не трогает. Время даёт порт `ports.Clock` ([ADR-0013](adr/0013-run-journal.md)).

Каждая генерация проходит через `Pipeline.cached`:

- ключ = `шаг/sha256(входы, влияющие на результат)`;
- если ключ есть в AssetStore, провайдер не вызывается, а в Ledger пишется запись `cached: true`;
- если нет — спрашиваем у провайдера оценку (`Estimate*`) и резервируем её в бюджете запуска. Если резерв не помещается в `Pipeline.MaxUSD`, провайдер не вызывается и запуск останавливается с `ErrBudgetExceeded` ([ADR-0006](adr/0006-run-budget.md));
- если помещается — генерируем, записываем фактическую стоимость в Ledger и в запись о запуске, атомарно сохраняем;
- если вызов упал, но сообщил оплаченные ответы, они всё равно проводятся по Ledger, бюджету и записи о запуске, и только потом возвращается ошибка. Упавший вызов без стоимости снимает резерв ([ADR-0008](adr/0008-llm-adapters.md)).

Резерв берётся один раз на вызов, поэтому оценка вызова с ретраями внутри адаптера покрывает все его попытки.

Стоимость записывается на то, к чему относится шаг: на кадр (`shot_id`), на главу (`chapter_id`, шаги LLM `bible` и `scenes`) или на проект (`project_id`, например character sheet). Если провайдер ретраит внутри вызова, каждая оплаченная попытка — отдельная запись Ledger с номером `attempt`. Неиспользованная попытка помечена `rejected`: при ошибке вызова или невалидной стоимости это все попытки, при успехе — все, кроме последней. Попытка, чья стоимость неизвестна или невалидна и записана по худшему случаю, помечена `estimated`. Ответ за $0 тоже считается попыткой. `Shot.CostUSD` есть только у шагов кадра; для полной стоимости главы или ролика суммируйте Ledger. Вызов, который упал после оплаченных попыток, всё равно попадает в Ledger и в бюджет ([ADR-0008](adr/0008-llm-adapters.md)).

Шаги LLM проходят через `Pipeline.cached`, как и остальные генерации. В ключ входит `Name()` анализатора или сценариста (провайдер, модель, effort, хеш промпта со схемой), поэтому смена модели или промпта не отдаёт старую Bible. Адаптер проверяет ответ по схеме из `contracts/` и по доменным инвариантам (`StoryBible.ValidateExtends`, `domain.ValidatePlan`) и при ошибке переспрашивает модель с текстом проблемы. Пайплайн повторяет те же доменные проверки после шага. Долю ответов, принятых с первой попытки, считает `Ledger.FirstTry(app.StepBible, app.StepScenes)`.

Лимит действует на один запуск, режима «без лимита» нет. Попадания в кэш бесплатны. Поэтому запуск, остановленный по лимиту, можно повторить с большим лимитом: заплатим только за то, что ещё не сгенерировано.

Отсюда два свойства, на которые опирается продукт: повторный запуск ничего не стоит (тест `TestRunChapterIsIdempotent`), а у каждого цента есть привязка к кадру, главе или проекту.

Каждая запись Ledger, включая каждую оплаченную попытку, хранит ключ ассета. `Shot.CostUSD` перед сохранением сцен пересчитывается из Ledger этого и прошлых запусков главы: это цена ассетов, на которые кадр ссылается, вместе с отклонёнными попытками того же вызова. Шаги главы и проекта к кадрам не относятся. Поэтому повторный запуск из кэша бесплатен для запуска, но не обнуляет стоимость кадров. Общий ассет относится к первому кадру, который его использует.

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
| 0 | Реальные image и TTS вместо фейков (LLM уже в `internal/adapters/anthropic`) | `internal/adapters/<provider>` |
| 0 | Сборка видео через ffmpeg | новый порт `Assembler` + `internal/adapters/ffmpeg` |
| 1 | Манга: панели, OCR, T0 | `workers/ml` + порт `PanelExtractor` |
| 2 | I2V-провайдеры, проверка консистентности | `internal/adapters/{seedance,kling,…}`, `workers/ml` |
| 2 | Temporal вместо in-process пайплайна | см. [ADR-0002](adr/0002-in-process-pipeline-first.md) |
| 3 | HTTP API, ревью-редактор, Postgres, S3 | `cmd/api`, `internal/adapters/{postgres,s3}` |

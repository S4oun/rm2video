# Архитектура RM2Video

## Слои

Гексагональная архитектура (ports & adapters), см. [ADR-0001](adr/0001-hexagonal-architecture.md).

```mermaid
flowchart LR
  cmd["cmd/*<br/>composition root"] --> adapters
  cmd --> app
  adapters["internal/adapters/*<br/>fake, fsstore, ffmpeg, anthropic, qwentts, elevenlabs, comfyui, mangapage, claudecli, refcrop, (seedance, kling, s3, postgres…)"] --> ports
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
| `domain` | Project, права на исходник, StoryBible, Scene, Shot, статусы, уровни рендера, валидация; CharacterBible, MangaChapter и линтер раскадровки; проекты, главы и джобы веб-сервиса | только stdlib |
| `ports` | Интерфейсы: StoryAnalyzer, Screenwriter, ImageGenerator, VideoProvider, SpeechSynth, Assembler, MangaStoryboarder, PageComposer, AssetStore, ProjectRepository, MangaRepository, RunJournal, Clock, ProjectStore, JobStore | `domain` |
| `app` | Pipeline, кэш генераций, Ledger, журнал запусков, VideoRouter; MangaService — очередь джоб веб-сервиса | `domain`, `ports` |
| `ingest` | Нарезка ранобе на главы, разбор `.docx` и `.epub` с иллюстрациями (позже — CBZ/PDF манги) | `domain` |
| `adapters` | Реализации портов | `domain`, `ports`, `contracts` |
| `contracts` | JSON Schema контрактов, встроенные в Go через `go:embed` ([ADR-0008](adr/0008-llm-adapters.md)) | ничего внутреннего |
| `cmd` | Сборка зависимостей, CLI и HTTP API | всё |

Правило проверяет `internal/archtest`: нарушение ломает `make check`.

## Пайплайн главы

```mermaid
flowchart TD
  A[Глава] --> P{Проект валиден,<br/>права заявлены?}
  P -- нет --> X
  P -- да --> U{Есть сохранённые<br/>сцены главы?}
  U -- не читаются или<br/>от другого текста --> X
  U --> R[Запись о запуске в журнал]
  R -- сцены есть --> L
  R -- сцен нет --> B[StoryAnalyzer → Story Bible]
  B --> C{Bible валидна?}
  C -- нет --> X[ошибка]
  C -- да --> D[Screenwriter → сцены и кадры]
  D --> E{Кадры ссылаются на Bible?}
  E -- нет --> X
  E -- да --> L[TTS по репликам всех кадров]
  L --> T{Каждый кадр ≤ 20 с,<br/>глава ≤ цели + 10%?}
  T -- нет --> X
  T -- да --> S[Лист для каждого персонажа<br/>из кадров T1–T3, шаг проекта]
  S --> F[Для каждого кадра]
  F --> G{Уровень}
  G -- T0 --> H[Панель манги]
  G -- T1–T3 --> I[Keyframe через ImageGenerator<br/>с листами персонажей]
  H --> J{T2/T3?}
  I --> J
  J -- да --> K[VideoRouter → VideoProvider<br/>на длительность из озвучки]
  J -- нет --> Q[Assembler: кадры и речь → mp4]
  K --> Q
  Q --> M[Стоимость кадров из Ledger,<br/>сохранить проект и сцены]
  M --> N[Исход и Ledger в запись о запуске]
```

Сохранённая глава продолжается, а не планируется заново ([ADR-0012](adr/0012-review-loop.md)). LLM-шаги пропускаются. Кадры `approved` и `rejected` остаются как есть, остальные проходят шаги с тем же `Take` через кэш, поэтому повтор с теми же флагами бесплатен. Сцены, которые не читаются или написаны по другому тексту или режиму, останавливают запуск до провайдеров.

Когда все кадры главы отрендерены, `Assembler` собирает один mp4: картинка кадра держится его длительность, реплики ложатся на свои тайминги. Шаг `assemble` идёт через `Pipeline.cached` и пишется на главу, не на кадр. Локальный ffmpeg ничего не стоит. CLI кладёт файл в `<out>/<id проекта>.mp4`. Нет ffmpeg в `PATH` — запуск останавливается с ошибкой, до провайдеров ([ADR-0015](adr/0015-ffmpeg-assembler.md)). Рядом пишется `<out>/<id проекта>.srt`: `domain.ChapterSRT` читает те же `StartSec`, `DurationSec` и длины кадров, паузы заново не считает ([ADR-0016](adr/0016-chapter-srt.md)).

Озвучка идёт первой, потому что длина аудио задаёт длительность кадра, а keyframe и клип делаются уже под неё ([ADR-0009](adr/0009-voice-first.md)). Сначала озвучиваются все кадры главы, и сумма длительностей сверяется с целью `Pipeline.TargetSec` (флаг `-target-sec`, 60 с по умолчанию; ту же цель получает сценарист). Глава длиннее цели больше чем на 10% останавливается с `ErrOverTarget`, пока потрачено только на LLM и озвучку; повтор с `-accept-length` (не входит в ключи кэша) рендерит её как есть, не платя за LLM и озвучку снова. Кадр с репликами длиннее 250 символов отклоняется ещё в плане, до озвучки. Длительность озвученного кадра = сумма реплик + 0,3 с между репликами + 0,5 с запаса, с округлением вверх до 0,1 с, не меньше 1,5 с. Кадр без реплик сохраняет длительность из сценария. Тайминги каждой реплики (`audio_key`, `start_sec`, `duration_sec` в `Line`) сохраняются в сценах для сборки и субтитров. Длину аудио считает адаптер TTS (`SpeechSynth.Duration`) по байтам, одинаково для свежего и закэшированного аудио, поэтому повторный запуск получает ту же длительность и попадает в кэш клипа.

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

Генерация, которая не относится к кадру, учитывается на свою цель: вызов LLM по главе — на главу (`chapter_id`), лист персонажа — на проект (`project_id`). Связь листа с персонажем даёт ключ ассета (`key`), который лежит в `Character.RefImages`.

Лимит действует на один запуск, режима «без лимита» нет. Попадания в кэш бесплатны. Поэтому запуск, остановленный по лимиту, можно повторить с большим лимитом: заплатим только за то, что ещё не сгенерировано.

Отсюда два свойства, на которые опирается продукт: повторный запуск ничего не стоит (тест `TestRunChapterIsIdempotent`), а у каждого цента есть привязка к кадру, главе или проекту.

Каждая запись Ledger, включая каждую оплаченную попытку, хранит ключ ассета. `Shot.CostUSD` перед сохранением сцен пересчитывается из Ledger этого и прошлых запусков главы: это цена ассетов, на которые кадр ссылается, вместе с отклонёнными попытками того же вызова. Шаги главы и проекта к кадрам не относятся. Поэтому повторный запуск из кэша бесплатен для запуска, но не обнуляет стоимость кадров. Общий ассет относится к первому кадру, который его использует.

### Логи

`Pipeline.cached` пишет одну запись `slog` на каждый шаг, при любом исходе: запуск, шаг, кадр, провайдер, `hit` или `miss`, длительность вызова, стоимость, ошибка. Адаптеры добавляют свои ретраи и подробности; шаг и кадр приходят к ним через `context`. Логгер передаётся полем, без него всё молчит. `domain` не логирует. CLI пишет логи только в stderr, флаг `-log-level` ([ADR-0019](adr/0019-structured-logging.md)).

### Листы персонажей

После озвучки и сверки длины главы, перед первым keyframe, пайплайн рисует лист для каждого персонажа, который встречается хотя бы в одном кадре T1–T3. Лист рисуется по `Appearance` и стилю проекта, сохраняется как ассет `ref_image` и записывается в `Character.RefImages`. Это шаг проекта (`forProject`): в Ledger у записи заполнен `project_id`, а ключ ассета связывает её с персонажем; в `Shot.CostUSD` лист не входит. Каждый keyframe рисуется в формате проекта (`Project.Aspect`, по умолчанию 9:16; формат входит в ключ) и получает байты листов своих персонажей в `KeyframeRequest.References`, и их хэши входят в ключ keyframe. Поэтому новая внешность перерисовывает ровно кадры этого персонажа. Референсы, загруженные пользователем, приоритетнее, и лист для такого персонажа не рисуется. LLM-шаги референсов не видят: анализатор и сценарист получают Story Bible без `ref_images`, а после анализатора они возвращаются из прошлой версии. Перерисованный лист не выбивает из кэша Story Bible и сценарий следующей главы ([ADR-0014](adr/0014-character-sheets-local-images.md)).

Имя image-провайдера (`ImageGenerator.Name()`) входит в ключи листа и keyframe, как имя видеопровайдера в ключ анимации. По умолчанию работает фейк. `-image comfyui` рисует на локальном ComfyUI бесплатно ([настройка](comfyui.md)).

### Озвучка: локальный воркер

`SpeechSynth` реализуют два адаптера ([ADR-0010](adr/0010-local-tts.md)), провайдер выбирает флаг CLI `-tts`:

- `qwen` (`internal/adapters/qwentts`) — основной. Модель Qwen3-TTS работает в Python-воркере `workers/ml/rm2v_ml/tts_server.py` на своей GPU. Go ходит к нему по HTTP на localhost (`POST /v1/speech`). Тело запроса — контракт `contracts/tts_request.schema.json`, ответ — WAV 16-bit PCM. Воркер только синтезирует. Кэш, бюджет, ретраи и выбор голоса остаются в Go.
- `elevenlabs` (`internal/adapters/elevenlabs`) — опциональный облачный провайдер. Запрашивается PCM 24 кГц, адаптер оборачивает его в WAV.

Язык реплики (русский или английский) адаптер определяет по алфавиту. Голоса назначает владелец проекта: `Project.Voices` (`domain.VoiceCast`, флаг `-voices`) задаёт голос провайдера диктору и персонажам. Story Bible голосов не содержит, поэтому смена каста не меняет ключи keyframe. В `Name()` адаптера входят модель и голоса по умолчанию, назначенный голос входит в ключ озвучки через запрос. Воркер сверяет модель в каждом запросе. Общий код адаптеров (длина WAV, голоса по умолчанию, ретраи только неоплачиваемых сбоев) лежит в `internal/adapters/ttskit`.

```mermaid
flowchart LR
  app["app.Pipeline<br/>cached, бюджет"] --> port["ports.SpeechSynth"]
  port -.-> qwen["qwentts<br/>ретраи, голоса, язык"]
  port -.-> eleven["elevenlabs"]
  qwen -- "HTTP localhost<br/>tts_request.schema.json → WAV" --> worker["workers/ml<br/>tts_server + Qwen3-TTS на GPU"]
  eleven -- HTTPS --> cloud["api.elevenlabs.io"]
```

## Статусы кадра

```mermaid
stateDiagram-v2
  [*] --> planned
  planned --> voiced: MarkVoiced, длительность из озвучки
  voiced --> keyframed
  keyframed --> animated: только T2/T3
  keyframed --> approved: только T0/T1
  animated --> approved
  voiced --> rejected
  keyframed --> rejected
  animated --> rejected
  approved --> rejected
  rejected --> planned
```

Переходы и их зависимость от уровня проверяет `domain.Shot`. В `voiced` кадр попадает только через `MarkVoiced`, который фиксирует длительность, поэтому keyframe не может появиться раньше озвучки. Кадр без реплик тоже проходит `voiced` (с пустой озвучкой). Отрендеренный кадр стоит в `keyframed` (T0/T1) или `animated` (T2/T3); проверять это нужно через `Shot.Rendered()`.

`rejected → planned` — путь перегенерации из ревью. При этом переходе растёт счётчик дублей `Shot.Take` и сбрасываются сгенерированные ассеты. `Take` входит в ключ кэша, поэтому новый дубль действительно генерируется заново.

### Ревью

`rm2v review` работает с сохранённой главой ([ADR-0012](adr/0012-review-loop.md)):

1. `sheet` пишет `projects/<id>/chapter-NNN.review.html`: картинка, id, статус, дубль и реплики каждого кадра.
2. `reject` переводит названные кадры в `rejected` (`Pipeline.RejectShots`). Провайдеры не вызываются.
3. `regen` делает новый дубль каждого отклонённого кадра и заново собирает mp4 и srt (`Pipeline.RegenerateRejected`). Остальные кадры не трогаются. Лимит, Ledger и журнал запусков действуют как в обычном запуске.

## Пайплайн манги

`Pipeline.RunManga` (команда `rm2v manga`) превращает главу в страницы манги ([ADR-0020](adr/0020-story-to-manga.md)):

```mermaid
flowchart TD
  A[Глава из .txt, .docx<br/>или .epub] --> P{Права заявлены,<br/>глава не пуста?}
  P -- нет --> X[ошибка]
  P -- да --> R[Запись о запуске в журнал]
  R --> B[Проход A: MangaStoryboarder<br/>→ CharacterBible]
  B --> K[KeepFixed: известные<br/>черты не меняются]
  K --> L[Проход B: MangaStoryboarder<br/>→ страницы и панели]
  L --> T{LintMangaChapter,<br/>R1–R10}
  T -- нарушения, до 2 раз --> L
  T -- всё ещё нарушения --> X
  T -- чисто --> S[Референсы: портреты из иллюстраций<br/>RefCropper, иллюстрации или листы]
  S --> I[ImageGenerator: чистые панели]
  I --> C[PageComposer: страница<br/>и разметка баблов]
  C --> E[Сохранить; cmd пишет<br/>PNG, CBZ и лист ревью]
```

Все шаги (`charbible`, `layout`, `refcrop`, `charsheet`, `panel`, `page`) идут через `Pipeline.cached`, поэтому лимит, Ledger, журнал и логи работают как у видео, а повтор бесплатен. До прохода линтера ничего не рисуется. Постоянные черты персонажа попадают в каждую панель дословно, реплики в запрос картинки не попадают. Состояние лежит в `projects/<id>/chapter-NNN.manga.json`, `project.json` манга только читает. Взятая оттуда стартовая Bible сохраняется в `chapter-NNN.manga-start.json`, поэтому запуск видео между двумя запусками манги не делает повтор платным.

С `-bible` главу вместо этого продолжает общий файл-канон. Правила слияния и порядок глав — в `domain` (`CharacterBible.MergeChapter`, `CanonLog`), файлы читает и пишет `cmd`: сам канон и его журнал `<out>/bibles/*.json`.

Сохранённую главу меняют `Pipeline.RegenMangaPanel` (`manga regen`, новый дубль одной панели) и `Pipeline.EditMangaText` (`manga edit-balloon`, текст бабла или SFX). Они проигрывают главу из кэша, генерируют только одну панель или ничего и собирают одну страницу. `RunManga` не заменяет главу с такими правками без `MangaRequest.DiscardEdits`.

По умолчанию работают фейки. Настоящие адаптеры: `-storyboarder anthropic` (`internal/adapters/anthropic`) или `claude-cli` (`internal/adapters/claudecli`, программа `claude` по подписке, те же промпты), `-image comfyui` (с `-comfyui-dual` панель с двумя персонажами рисует отдельный воркфлоу) и `-composer rm2v-manga` (`internal/adapters/mangapage` запускает программу из `workers/ml`). `rm2v-refcrop` оттуда же (`internal/adapters/refcrop`) включается сам, если установлен. Их ограничения — в [ADR-0020](adr/0020-story-to-manga.md#адаптеры).

## Веб-сервис

`rm2v serve` даёт те же шаги манги по HTTP ([ADR-0021](adr/0021-http-api-serve.md)):

```mermaid
flowchart LR
  web["Manga Studio в браузере<br/>cmd/rm2v/web, embed.FS"] -- "HTTP, JSON" --> api["cmd/rm2v<br/>маршруты, CORS, лимиты"]
  api --> svc["app.MangaService<br/>проекты, очередь джоб"]
  svc -- "RunManga, RegenMangaPanel,<br/>EditMangaText" --> pipe["app.Pipeline<br/>кэш, бюджет, журнал"]
  svc --> store["ports.ProjectStore,<br/>ports.JobStore"]
  store -.-> fs["fsstore"]
```

Генерация — джоба: `queued → running → succeeded | failed | canceled`, переходы проверяет `domain.Job`. На главу одна активная джоба, джобы одного проекта идут по очереди, потому что главы продолжают общую Bible `projects/<id>/bible.json`. Разбор файла (`Parse`), сборку пайплайна (`NewPipeline`), Bible (`OpenCanon`), журнал канона (`CanonLog`) и экспорт (`Export`) `cmd` передаёт в `MangaService` функциями: `app` не импортирует `ingest` и адаптеры.

Веб-интерфейс — статические `index.html`, `styles.css` и `app.js`, вшитые в бинарник: `/` и `/assets/{name}` отдаёт тот же сервер. Он клиент того же API и своих правил не содержит. Редактор панелей читает `GET .../chapters/{chapterId}/panels` (`domain.ChapterPanels`): номера и id панелей, баблы и SFX в том виде, в каком их принимают `regen` и `edit-balloon`.

## Где что будет жить дальше

| Фаза | Что добавляется | Куда |
|---|---|---|
| 0 | Image — локальный ComfyUI (`internal/adapters/comfyui`, [ADR-0014](adr/0014-character-sheets-local-images.md)), облачный позже (LLM уже в `internal/adapters/anthropic`, TTS — в `internal/adapters/{qwentts,elevenlabs}` + воркер `workers/ml`, [ADR-0010](adr/0010-local-tts.md)) | `internal/adapters/<provider>` |
| 0 | Сборка видео через системный ffmpeg ([ADR-0015](adr/0015-ffmpeg-assembler.md)): H.264/AAC, длительность по таймингам кадров. Файл субтитров SRT — из тех же таймингов ([ADR-0016](adr/0016-chapter-srt.md)). Движение T1 и прожиг субтитров — следующий рецепт сборщика | `internal/adapters/ffmpeg`, порт `Assembler`; SRT — `domain.ChapterSRT`, пишет `cmd` |
| M2 | Чего не хватает компоновщику `manga_page.py`: координаты баблов, стили SFX, говорящий за кадром, сетка на 5–6 панелей ([ADR-0020](adr/0020-story-to-manga.md#вёрстка-mangapagecomposer)) | `workers/ml`, `internal/adapters/mangapage` |
| 1 | Манга: панели, OCR, T0 | `workers/ml` + порт `PanelExtractor` |
| 2 | I2V-провайдеры, проверка консистентности | `internal/adapters/{seedance,kling,…}`, `workers/ml` |
| 2 | Temporal вместо in-process пайплайна | см. [ADR-0002](adr/0002-in-process-pipeline-first.md) |
| 3 | Аутентификация и ревью-редактор поверх `rm2v serve` (веб-студия уже есть), Postgres, S3 | `internal/adapters/{postgres,s3}` за портами `ProjectStore`, `JobStore`, `AssetStore` |

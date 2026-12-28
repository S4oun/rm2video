# RM2Video

Сервис, который превращает ранобе и мангу в видео: текст или страницы → Story Bible → сценарий → shot list → озвучка → ключевые кадры → анимация → сборка.

Сейчас в репозитории фаза 0: рабочее ядро на фейковых провайдерах. Пайплайн проходит целиком, считает стоимость и кэширует генерации. В конце он собирает mp4 системным ffmpeg: кадры и озвучка, вертикальный H.264 с AAC ([ADR-0015](docs/adr/0015-ffmpeg-assembler.md)). Файл — `out/<id>.mp4`, id берётся из имени входного файла. Рядом лежит `out/<id>.srt`: субтитры по тем же таймингам реплик ([ADR-0016](docs/adr/0016-chapter-srt.md)). Картинки (keyframe и листы персонажей) можно рисовать на своей видеокарте через локальный ComfyUI, флаг `-image comfyui`, см. [docs/comfyui.md](docs/comfyui.md).

## Быстрый старт

```bash
make check   # линтеры и тесты, то же, что в CI
make demo    # прогон демо-главы, результат в ./out
make demo    # второй прогон: spent_usd = 0, всё из кэша
```

Нужны Go 1.24+, Python 3.11+, `golangci-lint` v2, `ruff` и `ffmpeg` в `PATH` (`ffprobe` идёт с ним). Без ffmpeg `make demo` останавливается с ошибкой и ролик не собирается. Для Python-тестов: `pip install -e "workers/ml[dev]"`.

### Ревью кадров

```bash
go run ./cmd/rm2v review sheet  -project demo                       # HTML-лист со всеми кадрами
go run ./cmd/rm2v review reject -project demo demo-ch001-sc1-sh1    # отклонить кадр, можно несколько id
go run ./cmd/rm2v review regen  -project demo -max-usd 1            # новый дубль отклонённых, mp4 и srt заново
```

`-project` — имя входного файла без расширения, `-out` (по умолчанию `out`) и `-chapter` (по умолчанию 1) — как у запуска главы. Лист лежит в `out/projects/<id>/chapter-001.review.html`, `reject` и `regen` его обновляют. `regen` нужны те же флаги `-style`, `-image`, `-tts`, `-target-sec`, что у запуска главы: в проекте они не хранятся. Остальные кадры он не трогает.

Повторный обычный запуск продолжает сохранённую главу: сценарист не вызывается, отклонённые кадры ждут `regen`. Чтобы спланировать главу заново, например после правки текста или с другим `-llm`, удалите `out/projects/<id>/chapter-001.scenes.json`. Если других сохранённых глав нет, удалите рядом и `project.json`: в нём Story Bible, и новый план может только дополнить её, но не убрать персонажей. Если другие главы есть, `project.json` нужен им, и прежние персонажи останутся ([ADR-0012](docs/adr/0012-review-loop.md)).

### Манга из рассказа

```bash
go run ./cmd/rm2v manga -in testdata/demo.txt -rights own                 # .txt, .docx или .epub
go run ./cmd/rm2v manga -in book.docx -rights own -chapter 2 -reading-dir rtl
```

Результат — в `out/projects/<id>/manga/chapter-001/`: страницы `pages/page-001.png` с разметкой баблов рядом, `chapter.cbz` и лист ревью `review.html`. Повтор бесплатен. Раскадровка с нарушениями правил манги останавливает запуск до картинок ([ADR-0020](docs/adr/0020-story-to-manga.md)).

По умолчанию всё делают фейки: панель из каждого абзаца, пустые рамки вместо текста в баблах. С настоящими адаптерами (Claude, ComfyUI, `rm2v-manga` из `workers/ml`):

```bash
pip install -e workers/ml            # даёт команду rm2v-manga
go run ./cmd/rm2v manga -in chapter.txt -rights own -max-usd 5 \
  -storyboarder anthropic -image comfyui -comfyui-checkpoint animagine-xl-4.0.safetensors -comfyui-dual \
  -composer rm2v-manga
```

Раскадровку можно получить и без ключа API, если на этом компьютере установлен Claude Code и выполнен вход по подписке (`claude auth login`):

```bash
go run ./cmd/rm2v manga -in chapter.docx -rights own -storyboarder claude-cli
```

- `-storyboarder claude-cli` запускает программу `claude`. Вызовы идут в лимиты подписки, оценка и расход — $0, поэтому `-max-usd` поднимать не нужно. Вход по ключу API команда не примет: такие вызовы платные.
- `-comfyui-dual` требует узла [ComfyUI-ppm](https://github.com/pamparamm/ComfyUI-ppm) (`AttentionCouplePPM`). Без узла уберите флаг: по умолчанию он выключен ради совместимости с серверами, где узла нет.
- `-max-usd 5` нужен для `-storyboarder anthropic`: с лимитом по умолчанию (1) запуск может оплатить персонажей и остановиться перед раскадровкой. Если лимит не задан, команда предупредит об этом до запуска.
- `rm2v-manga` нужен системный шрифт с кириллицей (Arial, DejaVu Sans, Liberation Sans, Noto Sans). Без него запуск остановится на вёрстке; готовые панели останутся в кэше.

| Флаг | Что делает |
|---|---|
| `-storyboarder fake\|anthropic\|claude-cli` | Кто пишет персонажей и раскадровку. Для `anthropic` нужны `ANTHROPIC_API_KEY` и, по желанию, `-llm-model`. Для `claude-cli` — установленный Claude Code со входом по подписке; `-claude-bin` — путь к `claude`, `-claude-timeout` — сколько ждать один его ответ (по умолчанию `20m`), без `-llm-model` берётся модель подписки по умолчанию |
| `-composer fake\|rm2v-manga` | Кто верстает страницы. `-manga-bin` — путь к `rm2v-manga` или к Python (`python`, `py`), в котором стоит `workers/ml`; при старте проверяется запуском с `--help` |
| `-comfyui-dual` | Рисовать панель с двумя персонажами воркфлоу `panel_dual`, чтобы внешность не смешивалась. Нужен узел ComfyUI-ppm ([docs/comfyui.md](docs/comfyui.md#два-персонажа-в-панели)) |
| `-layout grid\|webtoon` | Раскладка `rm2v-manga`, по умолчанию `grid`. Страница на 5–6 панелей всегда собирается лентой |
| `-page-style none\|bw_screentone\|color` | Фильтр рисунка `rm2v-manga`. По умолчанию `bw_screentone` для `bw_manga`, `color` для `color_webtoon` |
| `-reading-dir ltr\|rtl` | Направление чтения, по умолчанию `ltr`. Короткое имя — `-reading` |
| `-manga-style bw_manga\|color_webtoon` | Стиль, по умолчанию `bw_manga`; `-style` добавляет к нему свои слова |
| `-bible <path>` | Общая Bible персонажей для глав из разных файлов и запусков: глава продолжает её вместо сохранённых глав проекта. Нет файла — он появится. После успешного запуска в неё добавляются новые персонажи, псевдонимы и неизвестные раньше черты, `arc_state` становится таким, как в новой главе (пустой, если состояние прошло), а известные черты и референсы, включая нарисованные листы, не меняются |
| `-discard-edits` | Заменить сохранённую главу, в которой есть правки `manga regen` или `manga edit-balloon`. Без флага запуск остановится до платных вызовов |
| `-illustrations=false` | Не брать картинки из `.docx` и `.epub` как референсы. По умолчанию иллюстрация становится референсом персонажа, если текст рядом называет только его |
| `-refcrop-bin <path>\|off` | Программа `rm2v-refcrop` из `workers/ml` (или Python, в котором она стоит): вырезает из иллюстрации портрет и делает референсом его. Без флага используется, если найдена в `PATH`. Если на картинке не ровно одно лицо, референсом остаётся вся картинка. `off` отключает |
| `-in`, `-out`, `-chapter`, `-rights`, `-max-usd`, `-image`, `-comfyui-*`, `-log-level` | Как у запуска главы |

Глава `.epub` — это XHTML-документ из `spine`; `-chapter` считает их с 1 в порядке чтения, вместе с обложкой и оглавлением, если они там есть. Документы с `linear="no"` пропускаются, если есть линейные. Документ, указанный в `spine` повторно, читается один раз. Если глава не читается до конца из-за разметки или кодировки (понимаются UTF-8, ASCII и windows-1251), ошибка будет только при выборе этой главы.

С `-bible` повтор главы с тем же текстом, раскадровщиком и флагами бесплатен, даже если после неё нарисованы следующие, и `arc_state` поздних глав он не возвращает назад. Для этого `rm2v` хранит в `<out>/bibles/` стартовую Bible каждой главы. Если исправить текст главы, она тоже начнёт со своей стартовой Bible, а не с персонажей и состояний следующих глав. Если вы поправили файл руками, следующий запуск начнёт с исправленного и может стоить денег. Правки, сделанные во время запуска, тоже сохраняются. На время записи рядом появляется `<bible>.lock`; если он остался после убитого процесса, команда назовёт его в ошибке, удалите его и повторите запуск. Референсы в файле — ключи хранилища, так что держите главы в одном `-out`.

Одну панель сохранённой главы можно исправить, не перерисовывая остальное:

```bash
go run ./cmd/rm2v manga regen -project demo -panel demo-ch001-p001-2
go run ./cmd/rm2v manga edit-balloon -project demo -panel 2 -balloon 1 -text "Ты опять опоздала."
```

| Команда | Что делает |
|---|---|
| `manga regen` | Рисует панель с новым seed, которого у неё ещё не было, и собирает заново её страницу. `-seed <n>` задаёт номер дубля; уже нарисованный дубль вернётся из кэша, `-seed 0` — исходная картинка. С номером текущего дубля команда только повторит экспорт, например если `chapter.cbz` был открыт в читалке |
| `manga edit-balloon` | Меняет текст бабла (`-balloon <order>`) или SFX (`-sfx <n>`, с 1) и собирает заново страницу. Картинки не рисуются, новый текст проходит линтер |

`-panel` — id панели из `review.html` или её номер в главе с 1. Повторите флаги картинок, стиля и вёрстки исходного запуска (`-image`, `-comfyui-*`, `-style`, `-composer`, `-layout`, `-page-style`): остальная глава берётся из кэша, а если ключи не совпали, команда остановится до платных вызовов. Раскадровщик не вызывается. Новый запуск `rm2v manga` по той же главе стёр бы такие правки, поэтому без `-discard-edits` он останавливается.

### Веб-студия и HTTP API

```bash
go run ./cmd/rm2v serve                                          # http://127.0.0.1:8080, фейки, $0
go run ./cmd/rm2v serve -cors-origin http://localhost:3000 -log-level info
```

Откройте напечатанный адрес в браузере: на `/` работает Manga Studio. В ней можно создать проект и загрузить главу (права нужно выбрать явно), запустить генерацию и следить за джобой, читать страницы сеткой или лентой, скачать CBZ, править баблы и SFX (0 GPU), перерисовать панель (1 GPU) и посмотреть CharacterBible. Интерфейс встроен в бинарник (`cmd/rm2v/web`), Node и сеть ему не нужны.

Сервис делает то же, что `rm2v manga`, для веб-клиента: глава загружается файлом, рисуется джобой, страницы отдаются по HTTP ([ADR-0021](docs/adr/0021-http-api-serve.md)). Аутентификации нет, поэтому не открывайте его наружу. Когда сервер готов, он печатает в stdout строку `{"listening":"http://..."}`. Ctrl-C останавливает его и отменяет джобы; оплаченное остаётся в кэше.

```bash
API=http://127.0.0.1:8080/api/v1
curl -s $API/projects -H 'Content-Type: application/json' -d '{"id":"demo-web","title":"Демо","rights":"own"}'
curl -s "$API/projects/demo-web/chapters?filename=demo.txt" --data-binary @testdata/demo.txt   # или -F file=@book.epub -F chapter=2
curl -s -X POST $API/projects/demo-web/chapters/ch001/generate                                 # 202 и job_id
curl -s $API/jobs/job-000001                                                                   # ждать succeeded
curl -s -OJ $API/projects/demo-web/chapters/ch001/chapter.cbz
```

Пути ниже — после `/api/v1`, `{ch}` — это `/projects/{projectId}/chapters/{chapterId}`:

| Запрос | Что делает |
|---|---|
| `GET /healthz` (без `/api/v1`) | `{"status":"ok"}` |
| `GET /config` | Раскадровщики для `generate`: `storyboarder` — по умолчанию, `storyboarders` — все доступные |
| `POST /projects` | Создать проект: `title`, `rights` (`own`, `licensed`, `public_domain`), по желанию `id` |
| `GET /projects`, `GET /projects/{projectId}` | Проекты, в том числе сделанные CLI; один проект с главами |
| `POST /projects/{projectId}/chapters` | Загрузить `.txt`, `.docx` или `.epub`: форма с `file`, `chapter` (номер внутри файла, по умолчанию 1) и `title` либо сам файл с `?filename=&chapter=&title=`. В проект, сделанный CLI, нужны ещё `rights` на этот файл |
| `GET /projects/{projectId}/chapters`, `GET {ch}` | Метаданные глав, без текста |
| `POST {ch}/generate` | Нарисовать главу: `max_usd` (1), `reading_dir` (`ltr`), `manga_style` (`bw_manga`), `style`, `discard_edits` (`false`), `illustrations` (`true`), `storyboarder` (из `GET /config`) |
| `POST {ch}/regen` | Новый дубль панели: `panel` (id или номер с 1), `seed`, `max_usd` |
| `POST {ch}/edit-balloon` | Другой текст: `panel`, `balloon` или `sfx` (с 1), `text`, `max_usd` |
| `GET /jobs/{jobId}` | Статус джобы: `queued`, `running`, `succeeded`, `failed`, `canceled`; `stage`, `run`, `spent_usd`, `limit_usd`, `cache_hits`, `error` |
| `GET /projects/{projectId}/jobs`, `GET {ch}/jobs` | Джобы проекта или главы |
| `GET /projects/{projectId}/bible` | Персонажи проекта, общие для глав |
| `GET /projects/{projectId}/bible/log` | `canon_log`: какие главы и в каком порядке дополняли персонажей и кого добавили |
| `GET {ch}/panels` | Страницы и панели отрисованной главы с номерами, баблами и SFX — то, что принимают `regen` и `edit-balloon`. До генерации `409 chapter_not_drawn` |
| `GET {ch}/pages`, `GET {ch}/pages/{page}` | Список страниц; PNG по номеру или имени `page-001` |
| `GET {ch}/chapter.cbz` | Архив главы |

`generate`, `regen` и `edit-balloon` отвечают `202` с заголовком `Location`. Пока джоба главы не кончилась, вторая получит `409`. Ошибки всегда в виде `{"error":{"code":"...","message":"..."}}`.

| Флаг | Что делает |
|---|---|
| `-addr` | Адрес, по умолчанию `127.0.0.1:8080` |
| `-out` | Каталог ассетов и проектов, по умолчанию `out`, общий с CLI. Один `serve` на каталог |
| `-cors-origin` | Origin веб-клиента; можно повторять или перечислить через запятую. По умолчанию никому |
| `-max-upload` | Наибольшая загрузка в МиБ, по умолчанию 64. JSON-запрос — до 64 КиБ |
| `-workers` | Сколько джоб идёт сразу, каждая из своего проекта. По умолчанию 1: GPU одна |
| `-shutdown-timeout` | Сколько при остановке ждать открытые запросы, а затем джобы, по умолчанию `15s` |
| `-style` | Слова к стилю для запросов без `style` и для глав, нарисованных CLI |
| `-image`, `-comfyui-*`, `-storyboarder`, `-llm-model`, `-claude-bin`, `-claude-timeout`, `-refcrop-bin`, `-composer`, `-manga-bin`, `-layout`, `-page-style`, `-log-level` | Как у `rm2v manga`. Ключи только из окружения |

`-storyboarder` задаёт раскадровщика по умолчанию. Кроме него доступен `fake`, остальные — нет: `anthropic` нельзя выбрать в запросе или в интерфейсе, если сервис запущен без `-storyboarder anthropic`. Неизвестное имя — `400`.

С `-storyboarder anthropic` передавайте `max_usd` около 5: лимита по умолчанию может не хватить на раскадровку. Для `claude-cli` это не нужно. После смены флагов картинок или вёрстки правка старой главы закончится `settings_changed`: нарисуйте главу заново.

Если `generate` раз за разом заканчивается `bible_not_saved`, от убитого процесса мог остаться `<out>/projects/<id>/bible.json.lock`. Лог сервиса (`-log-level error`) назовёт файл. Проверьте, что Bible не пишет другой `rm2v`, удалите его и повторите `generate`: оплаченное возьмётся из кэша.

### Настоящий LLM

По умолчанию Story Bible и сценарий пишут фейки. Claude API включается только флагом, ключ берётся из окружения:

```bash
export ANTHROPIC_API_KEY=...   # только из окружения, в логи и файлы не попадает
go run ./cmd/rm2v -in testdata/demo.txt -rights own -llm anthropic -max-usd 3
```

| Флаг / переменная | Что делает |
|---|---|
| `-llm fake\|anthropic` | Кто пишет Bible и сценарий. По умолчанию `fake`: ключ в окружении сам по себе ничего не включает |
| `-llm-model` | Модель Claude, по умолчанию `claude-opus-5-5`. Модель без цены в адаптере не запустится |
| `-target-sec` | Целевая длительность ролика по главе в секундах, по умолчанию 60. Уходит сценаристу |
| `ANTHROPIC_API_KEY` | Ключ Claude API, нужен для `-llm anthropic` |

Главы на русском и английском; ролик получается на языке главы, перевода нет. `-max-usd` резервирует под каждый LLM-вызов худший случай (все попытки, полный `max_tokens`), поэтому нужен запас: около 3 на главу. Списывается реальная сумма, она видна в `spent_usd`. `llm_calls` и `llm_first_try` в итоге запуска показывают, сколько вызовов LLM приняты с первой попытки ([ADR-0008](docs/adr/0008-llm-adapters.md)).

### Озвучка

По умолчанию озвучку делает фейк (`-tts fake`), сеть не нужна. Настоящая озвучка ([ADR-0010](docs/adr/0010-local-tts.md)):

```bash
# локально, Qwen3-TTS на NVIDIA GPU
# torch с CUDA ставится до остального, на Windows обычный PyPI даёт сборку только для CPU:
# https://pytorch.org/get-started/locally/ (например, --index-url https://download.pytorch.org/whl/cu128)
pip install -e "workers/ml[tts]"     # именно -e: воркер читает схему контракта из рабочей копии
python -m rm2v_ml.tts_server --device cuda:0 --port 8090
go run ./cmd/rm2v -in chapter.txt -rights own -tts qwen -voices voices.json

# опционально, ElevenLabs: ключ из окружения, голос каждому говорящему в voices.json
ELEVENLABS_API_KEY=... go run ./cmd/rm2v -in chapter.txt -rights own -tts elevenlabs -tts-usd-per-1k-chars 0.30 -voices voices.json
```

Голоса назначает владелец проекта в `voices.json`: `{"narrator": "<голос>", "characters": {"char-1": "<голос>"}}`. Id персонажей берутся из `story_bible` в `out/projects/<id>/project.json` после пробного прогона с `-tts fake` (остановленный запуск проект не сохраняет; следующий запуск продолжит его Story Bible и сценарий). Qwen озвучивает неназначенных своими голосами по умолчанию, ElevenLabs требует голос для каждого.

Флаг `-target-sec` (по умолчанию 60) кроме сценариста задаёт проверку: если озвученная глава длиннее цели больше чем на 10%, запуск останавливается до картинок ([ADR-0009](docs/adr/0009-voice-first.md)). Повтор с теми же флагами плюс `-accept-length` рендерит её как есть: сценарий и озвучка берутся из кэша, заново платятся только картинки. Смена `-target-sec` просит у сценариста новый сценарий и платит за него снова, если глава ещё не сохранена.

| Флаг / переменная | Что делает |
|---|---|
| `-tts fake\|qwen\|elevenlabs` | Кто озвучивает. По умолчанию `fake`: ни воркер, ни ключ в окружении сами по себе ничего не включают |
| `-tts-url` | Адрес Qwen-воркера, по умолчанию `http://127.0.0.1:8090` |
| `-tts-model` | Модель; для `qwen` должна совпадать с `--model` воркера (по умолчанию `Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice`) |
| `-tts-usd-per-1k-chars` | Цена за 1000 символов для бюджета: для `qwen` стоимость своей GPU (по умолчанию 0); для `elevenlabs` обязательна — цена вашего тарифа, не ниже прайса ($0,10 для multilingual_v2) |
| `-accept-length` | Рендерить главу, озвученную длиннее `-target-sec` больше чем на 10%; сценарий и озвучка из кэша |
| `-voices` | Файл каста голосов |
| `ELEVENLABS_API_KEY` | Ключ ElevenLabs, нужен для `-tts elevenlabs` |

### Логи

`-log-level debug|info|warn|error` включает структурированные логи в stderr, по умолчанию они выключены (`off`). Флаг действует на запуск главы, `review reject` и `review regen`; `review sheet` ничего не логирует. На `info` каждый шаг — одна строка: шаг, кадр, провайдер, попадание в кэш, длительность вызова, стоимость. `debug` добавляет начало вызовов и подробности адаптеров. В stdout остаётся только итог ([ADR-0019](docs/adr/0019-structured-logging.md)).

```bash
go run ./cmd/rm2v -in testdata/demo.txt -rights own -log-level info > summary.json 2> run.log
```

## Структура

```
cmd/rm2v/              CLI, HTTP API (serve) и веб-студия (web/), composition root
internal/
  domain/              модель и инварианты (Project, StoryBible, Scene, Shot)
  ports/               интерфейсы к внешнему миру
  app/                 пайплайн, кэш генераций, Ledger, роутер провайдеров, очередь джоб веб-сервиса
  ingest/              разбор исходников: главы из .txt, .docx и .epub, иллюстрации из .docx и .epub
  adapters/
    fake/              офлайн-реализации всех генеративных портов
    fsstore/           хранилище ассетов, проектов и джоб на диске
    anthropic/         StoryAnalyzer, Screenwriter и MangaStoryboarder на Claude API; промпты манги
    claudecli/         MangaStoryboarder через программу claude по подписке, $0 за вызов
    qwentts/           озвучка через локальный Qwen3-TTS-воркер
    elevenlabs/        озвучка через ElevenLabs (опционально)
    ttskit/            общее для TTS: длина WAV, голоса, ретраи
    logkit/            общее для логов адаптеров, `logtest` для тестов
    comfyui/           keyframe и листы персонажей на локальном ComfyUI
    ffmpeg/            сборка mp4 системным ffmpeg (H.264 + AAC)
    mangapage/         вёрстка страниц манги программой rm2v-manga
    refcrop/           портреты из иллюстраций программой rm2v-refcrop
    prockit/           общее для адаптеров, которые запускают программы
  archtest/            тест правила зависимостей между слоями
contracts/             JSON Schema + примеры (Go ⇄ Python ⇄ LLM), go:embed для Go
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

## Планы: Grok

Следующие провайдеры подключаются отдельными адаптерами через порты: Grok API для Story Bible и сценария, Grok Imagine для ключевых кадров и анимации, Grok Bots для автоматизации прогонов.

## Лицензия

[MIT](LICENSE)

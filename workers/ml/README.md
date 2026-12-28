# ML-воркеры: локальный стек фазы 0

Стек рассчитан на RTX 2060 SUPER 8 ГБ (Turing): изображения рисует ComfyUI с WAI-Illustrious-SDXL v17.0, озвучку делает Qwen3-TTS 0.6B. Обе модели сразу в 8 ГБ не помещаются, поэтому стадии идут строго по очереди, и каждая отдаёт видеопамять следующей.

На живых моделях стек ещё не запускался: весов на машине нет (см. «Чего не хватает»), тесты идут на фейках.

## Что нужно

Пути указаны относительно папки ComfyUI. Скрипты ничего не скачивают, файлы кладёте вы сами.

| Компонент | Куда |
|---|---|
| WAI-Illustrious-SDXL v17.0 | `models/checkpoints/waiIllustriousSDXL_v170.safetensors` |
| IP-Adapter PLUS FACE для SDXL | `models/ipadapter/ip-adapter-plus-face_sdxl_vit-h.safetensors` (папку `ipadapter` нужно создать) |
| CLIP Vision ViT-H | `models/clip_vision/CLIP-ViT-H-14-laion2B-s32B-b79K.safetensors` |
| Узел [ComfyUI_IPAdapter_plus](https://github.com/cubiq/ComfyUI_IPAdapter_plus) | `custom_nodes/ComfyUI_IPAdapter_plus` |
| Пакеты `qwen-tts` и `torch` с CUDA | отдельное окружение воркера |
| Веса `Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice` | кэш Hugging Face |

- Файл чекпоинта на вашей странице загрузки может называться иначе. Preflight примет любое имя с `wai…illustrious…17`, а в `-comfyui-checkpoint` передайте настоящее.
- IP-Adapter и CLIP Vision не переименовывайте: `IPAdapterUnifiedLoader` ищет их по имени.
- Не ставьте `qwen-tts` в окружение ComfyUI: пакеты могут потребовать разные версии зависимостей.
- На Windows `torch` из PyPI обычно собран без CUDA. Сначала поставьте сборку с CUDA с индекса PyTorch, потом `pip install -e ".[tts]"`.

## Проверка перед запуском

```bash
cd workers/ml
python -m rm2v_ml.phase0_preflight --comfyui-dir <path/to/comfyui>
```

Запускайте тем Python, в котором стоит TTS-воркер: наличие `qwen-tts` проверяется в текущем интерпретаторе. Скрипт печатает список `MISSING` с ожидаемыми путями и возвращает 1, если чего-то нет. При запущенном ComfyUI он ещё спрашивает у сервера, знает ли узел пресет `PLUS FACE (portraits)`. Пути меняются флагами `--models-dir`, `--custom-nodes-dir`, `--checkpoint`, `--hf-cache`, `--tts-model`.

### Чего не хватает на этой машине (28.12.2026)

ComfyUI 0.50.0 лежит в `<path/to/comfyui>`. Нет:

- чекпоинта WAI-Illustrious-SDXL v17.0: `models/checkpoints` пуста;
- модели IP-Adapter PLUS FACE: папки `models/ipadapter` нет;
- CLIP Vision ViT-H: `models/clip_vision` пуста;
- узла ComfyUI_IPAdapter_plus: в `custom_nodes` только ComfyUI-GGUF;
- пакета `qwen-tts` и весов Qwen3-TTS 0.6B.

## Порядок запуска

Внутри одного запуска `rm2v` сначала озвучивает всю главу, потом рисует ([ADR-0009](../../docs/adr/0009-voice-first.md)), и память между стадиями сам не освобождает. Поэтому запусков два, а готовое второй берёт из кэша. Все остальные флаги (`-in`, `-style`, `-aspect`, `-llm`, `-out` и прочие) в обоих запусках должны совпадать, иначе кэш не сработает и ComfyUI снова займёт карту вместе с TTS.

```bash
# 1. ComfyUI рисует, озвучка фейковая. Команда из папки ComfyUI:
python main.py --listen 127.0.0.1 --port 8188

# Из корня репозитория:
go run ./cmd/rm2v -in testdata/demo.txt -rights own -accept-length \
  -image comfyui -comfyui-checkpoint waiIllustriousSDXL_v170.safetensors \
  -comfyui-workflows workers/ml/workflows

# 2. ComfyUI отдаёт память (из workers/ml)
python -m rm2v_ml.vram comfyui --min-free-mib 4000

# 3. TTS-воркер загружает модель (из workers/ml, в отдельном терминале)
python -m rm2v_ml.tts_server

# 4. Тот же запуск с настоящей озвучкой: картинки берутся из кэша
go run ./cmd/rm2v -in testdata/demo.txt -rights own \
  -image comfyui -comfyui-checkpoint waiIllustriousSDXL_v170.safetensors \
  -comfyui-workflows workers/ml/workflows \
  -tts qwen -tts-model Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice

# 5. TTS отдаёт память, можно снова рисовать (из workers/ml)
python -m rm2v_ml.vram tts
```

`-accept-length` нужен только в шаге 1: длина фейковой озвучки ничего не говорит о настоящей. ComfyUI в шаге 4 может работать, но рисовать ему нечего.

### `-tts-model` обязателен

По умолчанию воркер загружает модель 0.6B, а Go-адаптер ждёт 1.7B. Без `-tts-model` каждый запрос получит 400 `model mismatch`. Проверка нужна: иначе звук одной модели попал бы в кэш под именем другой. Если запускаете воркер с другим `--model`, передайте то же значение в `-tts-model`.

## TTS-воркер

| Флаг | По умолчанию | Зачем |
|---|---|---|
| `--model` | `Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice` | модель |
| `--dtype` | `fp16` | `fp16`, `bf16` или `fp32`; у Turing нет аппаратного BF16 |
| `--attn` | `sdpa` | `sdpa`, `eager` или `flash_attention_2`; FlashAttention 2 не поддерживает Turing |
| `--device` | `cuda:0` | устройство |
| `--host`, `--port` | `127.0.0.1`, `8090` | адрес |

- Если в fp16 звук пустой или шумит, либо генерация падает на `inf`/`nan`, попробуйте `--dtype fp32`: памяти уйдёт примерно вдвое больше.
- Настроение кадра адаптер передаёт в поле `instruct`. Насколько мне известно, вариант 0.6B инструкции стиля не поддерживает и игнорирует их; проверьте на слух.

`POST /v1/unload` дожидается текущей реплики, выгружает модель и отвечает, сколько памяти осталось у аллокатора PyTorch:

```json
{"status": "unloaded", "model": "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice", "cuda_allocated_mib": 0.0, "cuda_reserved_mib": 0.0}
```

Следующий `POST /v1/speech` загрузит модель снова, поэтому первая реплика после выгрузки идёт дольше. При остановке по Ctrl+C модель тоже выгружается. Контекст CUDA (несколько сотен МиБ) остаётся у процесса до его завершения: если памяти впритык, остановите воркер.

## Освобождение памяти

`python -m rm2v_ml.vram comfyui` (после установки пакета — `rm2v-free comfyui`) отправляет ComfyUI `POST /free`. Сервер только ставит флаг и выгружает модели позже, поэтому команда ждёт, пока память действительно вернётся. Если очередь ComfyUI не пуста или память не освободилась за `--timeout` секунд, код возврата 1.

`--min-free-mib N` дополнительно требует N МиБ свободными по `nvidia-smi`, то есть с учётом всех программ. Браузер и рабочий стол на этой машине занимали около 2,4 ГБ, так что лишнее лучше закрыть. Адреса не с этой машины команда отклоняет без `--allow-remote`.

## ComfyUI на 8 ГБ

Начните без дополнительных флагов. В установленной версии 0.50.0 по умолчанию работает динамическое управление памятью, и `--lowvram` при нём ничего не делает. Если памяти не хватает:

1. `--reserve-vram 1` оставляет 1 ГБ другим программам.
2. `--disable-dynamic-vram --lowvram` переносит текстовые энкодеры на процессор.
3. `--novram` — самый медленный вариант.

Не включайте `--highvram`, `--gpu-only` и флаги `--bf16-*`.

## Workflow

`workflows/` передаётся в `-comfyui-workflows`; плейсхолдеры и правила описаны в [docs/comfyui.md](../../docs/comfyui.md).

| Файл | Отличие от встроенного |
|---|---|
| `charsheet.json` | нет; размер 1536×1024 подставляет адаптер |
| `keyframe.json` | нет |
| `keyframe_ref.json` | пресет `PLUS FACE (portraits)`, вес 0.35, `weight_type` `standard` |

PLUS FACE рассчитан на портрет, а адаптер передаёт лист персонажа целиком, где лицо мелкое. Если сходство слабое, подайте вместо листа крупный портрет персонажа.

## Страницы манги

`rm2v_ml/manga_page.py` собирает из готовых кадров страницы манги: сетка панелей, пузыри с репликами, плашки с текстом рассказчика. Нужен только Pillow, без GPU и сети.

```bash
python -m rm2v_ml.manga_page --spec pages.json --out pages/
# после установки пакета: rm2v-manga --spec pages.json --out pages/
```

```json
{
  "pages": [
    {"panels": [
      {
        "image": "panel-1.png",
        "narration": ["Наступила ночь."],
        "dialogue": [{"speaker": "???", "text": "Кто здесь?"}]
      }
    ]}
  ]
}
```

Результат — `page-01.png`, `page-02.png` и так далее. Файлы с такими именами перезаписываются, лишние страницы от прошлого запуска не удаляются.

| Флаг | По умолчанию | Зачем |
|---|---|---|
| `--width`, `--height` | `1240`, `1754` | размер страницы в пикселях |
| `--images-dir` | папка файла `--spec` | откуда считать пути `image` |
| `--font` | системный шрифт | файл TrueType или OpenType |

- **Панели.** На странице их от 1 до 4: одна на всю страницу; две друг под другом; широкая сверху и две снизу; сетка 2×2. Картинка заполняет панель целиком, лишнее обрезается по краям от центра.
- **Порядок чтения** — сверху вниз и слева направо, а не справа налево, как в японской манге.
- **Текст.** Плашки стоят слева вверху, пузыри идут ниже, чередуя стороны. Шрифт уменьшается, пока текст не поместится. Если не помогает и самый мелкий, команда завершается с ошибкой, а не обрезает текст. Поле `speaker` необязательно и на странице не печатается.
- **Шрифт.** Берётся первый найденный из Arial, Segoe UI, Times New Roman, DejaVu Sans, Liberation Sans, Noto Sans. Если нет ни одного, остаётся встроенный шрифт Pillow: в нём может не быть кириллицы, поэтому команда предупредит, а вам лучше передать `--font`.

## Проверки

```bash
cd workers/ml
uv run --python 3.12 --extra dev ruff check .
uv run --python 3.12 --extra dev ruff format --check .
uv run --python 3.12 --extra dev python -m pytest -q
```

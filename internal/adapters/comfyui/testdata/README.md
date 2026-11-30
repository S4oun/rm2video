Ответы ComfyUI для тестов адаптера. Формат взят из HTTP API ComfyUI (`server.py`: `/prompt`, `/history/{id}`, `/upload/image`), идентификаторы и имена файлов заменены на тестовые. Перезаписать с живого сервера: выполнить запрос из теста `curl`-ом к локальному ComfyUI и сохранить тело ответа сюда, без правок.

`history_preview_and_save.json` и `history_preview_only.json` получены из `history_success.json`: добавлен выход `PreviewImage` (тип `temp`), а в последнем файле `SaveImage` убран.

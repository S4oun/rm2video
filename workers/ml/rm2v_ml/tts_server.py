"""Local TTS worker: serves Qwen3-TTS over HTTP to the Go adapter.

The Go side (internal/adapters/qwentts) owns caching, budget and retries; this
process only turns one line of text into 16-bit PCM WAV on the GPU. The
request body is contracts/tts_request.schema.json. See
docs/adr/0009-local-tts.md.

Run: python -m rm2v_ml.tts_server --device cuda:0 --port 8090
"""

from __future__ import annotations

import argparse
import contextlib
import io
import json
import sys
import threading
import wave
from array import array
from collections.abc import Iterable
from dataclasses import dataclass
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Protocol

from rm2v_ml.contracts import validator

DEFAULT_MODEL = "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice"

# Language codes the Go adapter sends, and the names Qwen3-TTS uses.
LANGUAGE_NAMES = {"ru": "Russian", "en": "English"}

# A line is at most 2000 characters (the schema), so 64 KiB is plenty.
MAX_BODY_BYTES = 64 * 1024


@dataclass(frozen=True)
class Audio:
    """Mono 16-bit little-endian PCM."""

    pcm16: bytes
    sample_rate: int


class BadRequestError(ValueError):
    """The request is well-formed but the model cannot serve it."""


class Synth(Protocol):
    """A text-to-speech model. Implementations need not be thread-safe."""

    name: str

    def speak(self, text: str, language: str, speaker: str, instruct: str) -> Audio: ...


def encode_wav(audio: Audio) -> bytes:
    """Wrap PCM in a WAV header; the Go side reads the length from it."""
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(1)
        w.setsampwidth(2)
        w.setframerate(audio.sample_rate)
        w.writeframes(audio.pcm16)
    return buf.getvalue()


def float_to_pcm16(samples: Iterable[float]) -> bytes:
    """Convert float samples in [-1, 1] to little-endian 16-bit PCM, clipping."""
    pcm = array("h", (int(max(-1.0, min(1.0, float(x))) * 32767) for x in samples))
    if sys.byteorder == "big":
        pcm.byteswap()
    return pcm.tobytes()


def request_errors(payload: object) -> list[str]:
    """Validation errors for a request, without echoing the line's text.

    The text is the user's chapter; it must not travel back in an error
    that ends up in logs.
    """
    out = []
    for e in sorted(validator("tts_request").iter_errors(payload), key=lambda e: list(e.path)):
        path = "/".join(map(str, e.absolute_path)) or "<root>"
        message = f"fails '{e.validator}'" if path == "text" else e.message
        out.append(f"{path}: {message}")
    return out


def resolve(wanted: str, supported: Iterable[str], what: str) -> str:
    """Return the model's own spelling of wanted, matched case-insensitively."""
    names = list(supported)
    for name in names:
        if name.lower() == wanted.lower():
            return name
    raise BadRequestError(f"unknown {what} {wanted!r}; the model has {sorted(names)}")


class QwenSynth:
    """Qwen3-TTS CustomVoice with preset speakers. Needs `pip install .[tts]` and a GPU."""

    def __init__(self, model_id: str = DEFAULT_MODEL, device: str = "cuda:0") -> None:
        # Imported here so the server and its tests run without torch.
        import torch
        from qwen_tts import Qwen3TTSModel

        self.name = model_id
        self._model = Qwen3TTSModel.from_pretrained(
            model_id, device_map=device, dtype=torch.bfloat16
        )
        supported = self._model.get_supported_languages()
        # Fail at startup, not on the first line, if a language is missing.
        self._languages = {
            code: resolve(name, supported, "language") for code, name in LANGUAGE_NAMES.items()
        }
        self._speakers = list(self._model.get_supported_speakers())

    def speak(self, text: str, language: str, speaker: str, instruct: str) -> Audio:
        wavs, sample_rate = self._model.generate_custom_voice(
            text=text,
            language=self._languages[language],
            speaker=resolve(speaker, self._speakers, "speaker"),
            instruct=instruct,
        )
        return Audio(pcm16=float_to_pcm16(wavs[0]), sample_rate=int(sample_rate))


def make_handler(synth: Synth) -> type[BaseHTTPRequestHandler]:
    """Build the request handler. One synthesis runs at a time: the GPU is shared."""
    lock = threading.Lock()

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            if self.path == "/healthz":
                self._json(HTTPStatus.OK, {"status": "ok", "model": synth.name})
            else:
                self._json(HTTPStatus.NOT_FOUND, {"error": f"no route {self.path}"})

        def do_POST(self) -> None:
            if self.path != "/v1/speech":
                self._json(HTTPStatus.NOT_FOUND, {"error": f"no route {self.path}"})
                return
            length = int(self.headers.get("Content-Length") or 0)
            if not 0 < length <= MAX_BODY_BYTES:
                self._json(HTTPStatus.BAD_REQUEST, {"error": f"body length {length} out of range"})
                return
            try:
                payload = json.loads(self.rfile.read(length))
            except ValueError as e:
                self._json(HTTPStatus.BAD_REQUEST, {"error": f"invalid JSON: {e}"})
                return
            problems = request_errors(payload)
            if problems:
                self._json(HTTPStatus.BAD_REQUEST, {"error": "; ".join(problems)})
                return
            if payload["model"] != synth.name:
                self._json(
                    HTTPStatus.BAD_REQUEST,
                    {
                        "error": f"model mismatch: the worker serves {synth.name}, "
                        f"the request is for {payload['model']}"
                    },
                )
                return
            try:
                with lock:
                    audio = synth.speak(
                        payload["text"],
                        payload["language"],
                        payload["speaker"],
                        payload["instruct"],
                    )
            except BadRequestError as e:
                self._json(HTTPStatus.BAD_REQUEST, {"error": str(e)})
                return
            except Exception as e:  # the model failed: the Go side may retry
                self._json(HTTPStatus.INTERNAL_SERVER_ERROR, {"error": f"{type(e).__name__}: {e}"})
                return
            if not audio.pcm16:
                self._json(HTTPStatus.INTERNAL_SERVER_ERROR, {"error": "model returned no audio"})
                return
            self._send(HTTPStatus.OK, "audio/wav", encode_wav(audio))

        def log_message(self, fmt: str, *args: object) -> None:
            # Only the request line is logged, never the text of the line.
            sys.stderr.write(f"tts: {fmt % args}\n")

        def _json(self, status: HTTPStatus, body: dict[str, str]) -> None:
            self._send(status, "application/json", json.dumps(body, ensure_ascii=False).encode())

        def _send(self, status: HTTPStatus, content_type: str, body: bytes) -> None:
            self.send_response(status)
            self.send_header("Content-Type", content_type)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    return Handler


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--host", default="127.0.0.1", help="listen address; keep it local")
    parser.add_argument("--port", type=int, default=8090)
    parser.add_argument("--model", default=DEFAULT_MODEL)
    parser.add_argument("--device", default="cuda:0")
    args = parser.parse_args(argv)

    # The schema is read from the repository checkout (`pip install -e`).
    # Fail now, not on the first request after a minute of model loading.
    validator("tts_request")
    synth = QwenSynth(args.model, args.device)
    server = ThreadingHTTPServer((args.host, args.port), make_handler(synth))
    print(f"tts: {args.model} on {args.device}, listening on {args.host}:{args.port}", flush=True)
    with contextlib.suppress(KeyboardInterrupt):
        server.serve_forever()
    return 0


if __name__ == "__main__":
    sys.exit(main())

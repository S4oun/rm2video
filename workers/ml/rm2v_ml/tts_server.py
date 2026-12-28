"""Local TTS worker: serves Qwen3-TTS over HTTP to the Go adapter.

The Go side (internal/adapters/qwentts) owns caching, budget and retries; this
process only turns one line of text into 16-bit PCM WAV on the GPU. The
request body is contracts/tts_request.schema.json. See
docs/adr/0010-local-tts.md.

The defaults fit an 8 GB Turing card (workers/ml/README.md): the 0.6B model in
fp16 with SDPA attention. The Go adapter defaults to the same model. The worker
refuses a request for a model it did not load, so after changing --model here,
run rm2v with the same value in -tts-model.

POST /v1/unload releases the model's GPU memory so ComfyUI can use the card;
the next /v1/speech loads the model again.

Run: python -m rm2v_ml.tts_server --device cuda:0 --port 8090
"""

from __future__ import annotations

import argparse
import contextlib
import gc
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
from typing import Any, Protocol

from rm2v_ml.contracts import validator

DEFAULT_MODEL = "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice"

# --dtype values and the torch attributes they name. Turing cards (RTX 20xx)
# have no native bf16, hence the fp16 default.
DTYPES = {"fp16": "float16", "bf16": "bfloat16", "fp32": "float32"}
DEFAULT_DTYPE = "fp16"

# FlashAttention 2 does not support Turing, hence the sdpa default.
ATTENTIONS = ("sdpa", "eager", "flash_attention_2")
DEFAULT_ATTENTION = "sdpa"

# Language codes the Go adapter sends, and the names Qwen3-TTS uses.
LANGUAGE_NAMES = {"ru": "Russian", "en": "English"}

# A line is at most 2000 characters (the schema), so 64 KiB is plenty.
MAX_BODY_BYTES = 64 * 1024


@dataclass(frozen=True)
class Audio:
    """Mono 16-bit little-endian PCM."""

    pcm16: bytes
    sample_rate: int


@dataclass(frozen=True)
class CudaMemory:
    """What this process's torch allocator holds on the GPU, in MiB.

    The CUDA context itself (a few hundred MiB) is not counted and stays
    until the process exits.
    """

    allocated_mib: float
    reserved_mib: float


class BadRequestError(ValueError):
    """The request is well-formed but the model cannot serve it."""


class Synth(Protocol):
    """A text-to-speech model. Implementations need not be thread-safe."""

    name: str

    def speak(self, text: str, language: str, speaker: str, instruct: str) -> Audio: ...

    def unload(self) -> CudaMemory:
        """Release the model. A later speak loads it again."""
        ...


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

    def __init__(
        self,
        model_id: str = DEFAULT_MODEL,
        device: str = "cuda:0",
        dtype: str = DEFAULT_DTYPE,
        attention: str = DEFAULT_ATTENTION,
    ) -> None:
        self.name = model_id
        self._device = device
        self._dtype = dtype
        self._attention = attention
        self._model: Any = None
        self._languages: dict[str, str] = {}
        self._speakers: list[str] = []
        # Fail at startup, not on the first line.
        self.load()

    @property
    def loaded(self) -> bool:
        return self._model is not None

    def load(self) -> None:
        """Load the model onto the device; does nothing if it is loaded."""
        if self.loaded:
            return
        # Imported here so the server and its tests run without torch.
        import torch
        from qwen_tts import Qwen3TTSModel

        model = Qwen3TTSModel.from_pretrained(
            self.name,
            device_map=self._device,
            dtype=getattr(torch, DTYPES[self._dtype]),
            attn_implementation=self._attention,
        )
        supported = model.get_supported_languages()
        self._languages = {
            code: resolve(name, supported, "language") for code, name in LANGUAGE_NAMES.items()
        }
        self._speakers = list(model.get_supported_speakers())
        self._model = model

    def unload(self) -> CudaMemory:
        """Drop the model and return its memory to the driver.

        Safe to call twice: it also clears what a failed load left behind.
        """
        import torch

        self._model = None
        gc.collect()  # the model has reference cycles; empty_cache cannot free live tensors
        if not self._device.startswith("cuda") or not torch.cuda.is_available():
            return CudaMemory(0.0, 0.0)
        torch.cuda.empty_cache()
        if hasattr(torch.cuda, "ipc_collect"):
            torch.cuda.ipc_collect()
        return CudaMemory(
            allocated_mib=round(torch.cuda.memory_allocated(self._device) / 2**20, 1),
            reserved_mib=round(torch.cuda.memory_reserved(self._device) / 2**20, 1),
        )

    def speak(self, text: str, language: str, speaker: str, instruct: str) -> Audio:
        self.load()
        wavs, sample_rate = self._model.generate_custom_voice(
            text=text,
            language=self._languages[language],
            speaker=resolve(speaker, self._speakers, "speaker"),
            instruct=instruct,
        )
        return Audio(pcm16=float_to_pcm16(wavs[0]), sample_rate=int(sample_rate))


def make_handler(synth: Synth, lock: threading.Lock | None = None) -> type[BaseHTTPRequestHandler]:
    """Build the request handler. One synthesis or unload runs at a time: the GPU is shared.

    Pass lock to use the synth outside the handler as well.
    """
    guard = lock or threading.Lock()

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self) -> None:
            if self.path == "/healthz":
                self._json(HTTPStatus.OK, {"status": "ok", "model": synth.name})
            else:
                self._json(HTTPStatus.NOT_FOUND, {"error": f"no route {self.path}"})

        def do_POST(self) -> None:
            if self.path == "/v1/unload":
                self._unload()
                return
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
                with guard:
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

        def _unload(self) -> None:
            # The body is not used, but closing with it unread resets the
            # connection before the client sees the answer.
            length = int(self.headers.get("Content-Length") or 0)
            if not 0 <= length <= MAX_BODY_BYTES:
                self._json(HTTPStatus.BAD_REQUEST, {"error": f"body length {length} out of range"})
                return
            self.rfile.read(length)
            try:
                with guard:  # waits for the line being spoken
                    memory = synth.unload()
            except Exception as e:
                self._json(HTTPStatus.INTERNAL_SERVER_ERROR, {"error": f"{type(e).__name__}: {e}"})
                return
            self._json(
                HTTPStatus.OK,
                {
                    "status": "unloaded",
                    "model": synth.name,
                    "cuda_allocated_mib": memory.allocated_mib,
                    "cuda_reserved_mib": memory.reserved_mib,
                },
            )

        def log_message(self, fmt: str, *args: object) -> None:
            # Only the request line is logged, never the text of the line.
            sys.stderr.write(f"tts: {fmt % args}\n")

        def _json(self, status: HTTPStatus, body: dict[str, str | float]) -> None:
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
    parser.add_argument(
        "--model", default=DEFAULT_MODEL, help="rm2v needs the same value in -tts-model"
    )
    parser.add_argument("--device", default="cuda:0")
    parser.add_argument("--dtype", choices=sorted(DTYPES), default=DEFAULT_DTYPE)
    parser.add_argument("--attn", choices=ATTENTIONS, default=DEFAULT_ATTENTION)
    args = parser.parse_args(argv)

    # The schema is read from the repository checkout (`pip install -e`).
    # Fail now, not on the first request after a minute of model loading.
    validator("tts_request")
    synth = QwenSynth(args.model, args.device, args.dtype, args.attn)
    lock = threading.Lock()
    try:
        with ThreadingHTTPServer((args.host, args.port), make_handler(synth, lock)) as server:
            print(
                f"tts: {args.model} ({args.dtype}, {args.attn}) on {args.device}, "
                f"listening on {args.host}:{args.port}; run rm2v with -tts-model {args.model}",
                flush=True,
            )
            with contextlib.suppress(KeyboardInterrupt):
                server.serve_forever()
    finally:
        with lock:
            synth.unload()
    return 0


if __name__ == "__main__":
    sys.exit(main())

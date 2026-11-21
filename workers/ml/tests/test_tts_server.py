import io
import json
import threading
import urllib.error
import urllib.request
import wave
from collections.abc import Iterator
from http.server import ThreadingHTTPServer
from pathlib import Path

import pytest

from rm2v_ml.contracts import CONTRACTS_DIR, errors
from rm2v_ml.tts_server import (
    Audio,
    BadRequestError,
    encode_wav,
    float_to_pcm16,
    make_handler,
    resolve,
)

GO_FIXTURES = Path(__file__).resolve().parents[3] / "internal" / "adapters" / "qwentts" / "testdata"


MODEL = "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice"


class StubSynth:
    """Speaks one second of silence per 14 characters, like the Go fake."""

    name = MODEL

    def __init__(self, fail: Exception | None = None) -> None:
        self.fail = fail
        self.calls: list[tuple[str, str, str, str]] = []

    def speak(self, text: str, language: str, speaker: str, instruct: str) -> Audio:
        self.calls.append((text, language, speaker, instruct))
        if self.fail:
            raise self.fail
        frames = 24000 * len(text) // 14
        return Audio(pcm16=b"\x00\x00" * frames, sample_rate=24000)


@pytest.fixture
def serve() -> Iterator:
    servers = []

    def start(synth: StubSynth) -> str:
        server = ThreadingHTTPServer(("127.0.0.1", 0), make_handler(synth))
        threading.Thread(target=server.serve_forever, daemon=True).start()
        servers.append(server)
        return f"http://127.0.0.1:{server.server_address[1]}"

    yield start
    for s in servers:
        s.shutdown()
        s.server_close()


def post(url: str, body: bytes) -> tuple[int, str, bytes]:
    req = urllib.request.Request(
        url + "/v1/speech", data=body, headers={"Content-Type": "application/json"}
    )
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            return resp.status, resp.headers["Content-Type"], resp.read()
    except urllib.error.HTTPError as e:
        return e.code, e.headers["Content-Type"], e.read()


def example() -> dict:
    return json.loads((CONTRACTS_DIR / "examples" / "tts_request.json").read_text("utf-8"))


def test_example_matches_schema():
    assert errors("tts_request", example()) == []


def test_speech_is_wav_of_the_right_length(serve):
    synth = StubSynth()
    status, ctype, body = post(serve(synth), json.dumps(example()).encode())
    assert (status, ctype) == (200, "audio/wav")
    with wave.open(io.BytesIO(body)) as w:
        assert (w.getnchannels(), w.getsampwidth(), w.getframerate()) == (1, 2, 24000)
        assert w.getnframes() == 24000 * 56 // 14  # the example line is 56 characters
    req = example()
    assert synth.calls == [(req["text"], "ru", "Ryan", "tense")]
    assert req["model"] == MODEL


# The Go adapter's tests replay this answer from testdata/qwen_400.json;
# the worker must still produce it.
def test_invalid_request_matches_go_fixture(serve):
    req = example() | {"language": "de"}
    status, ctype, body = post(serve(StubSynth()), json.dumps(req).encode())
    assert (status, ctype) == (400, "application/json")
    assert json.loads(body) == json.loads((GO_FIXTURES / "qwen_400.json").read_text("utf-8"))


# A worker that loaded another model refuses the request; the Go adapter's
# tests replay this answer from testdata/qwen_400_model.json.
def test_model_mismatch_matches_go_fixture(serve):
    synth = StubSynth()
    synth.name = "Qwen/Qwen3-TTS-12Hz-0.6B-CustomVoice"
    status, _, body = post(serve(synth), json.dumps(example()).encode())
    assert status == 400
    assert json.loads(body) == json.loads((GO_FIXTURES / "qwen_400_model.json").read_text("utf-8"))
    assert synth.calls == []


# The line's text is the user's chapter: errors never quote it.
def test_too_long_text_is_not_echoed(serve):
    secret = "Тайная глава. " * 200
    status, _, body = post(serve(StubSynth()), json.dumps(example() | {"text": secret}).encode())
    assert status == 400
    error = json.loads(body)["error"]
    assert "Тайная" not in error
    assert error.startswith("text: fails 'maxLength'")


@pytest.mark.parametrize(
    ("body", "fragment"),
    [
        (b"{not json", "invalid JSON"),
        (json.dumps(example() | {"text": ""}).encode(), "text"),
        (json.dumps(example() | {"seed": 1}).encode(), "seed"),
        (json.dumps({k: v for k, v in example().items() if k != "speaker"}).encode(), "speaker"),
    ],
)
def test_bad_requests_are_rejected_before_the_model(serve, body, fragment):
    synth = StubSynth()
    status, _, raw = post(serve(synth), body)
    assert status == 400
    assert fragment in json.loads(raw)["error"]
    assert synth.calls == []


@pytest.mark.parametrize(
    ("fail", "status"),
    [(BadRequestError("unknown speaker 'Nobody'"), 400), (RuntimeError("CUDA out of memory"), 500)],
)
def test_model_errors(serve, fail, status):
    got, _, raw = post(serve(StubSynth(fail)), json.dumps(example()).encode())
    assert got == status
    assert str(fail) in json.loads(raw)["error"]


def test_healthz(serve):
    with urllib.request.urlopen(serve(StubSynth()) + "/healthz", timeout=5) as resp:
        assert json.loads(resp.read()) == {"status": "ok", "model": MODEL}


def test_float_to_pcm16_clips():
    pcm = float_to_pcm16([0.0, 1.0, -1.0, 2.0, -2.0])
    assert pcm == bytes.fromhex("0000 ff7f 0180 ff7f 0180".replace(" ", ""))


def test_resolve_matches_case_insensitively():
    assert resolve("Russian", ["english", "russian"], "language") == "russian"
    with pytest.raises(BadRequestError, match="unknown speaker"):
        resolve("Nobody", ["Ryan"], "speaker")


def test_encode_wav_roundtrip():
    with wave.open(io.BytesIO(encode_wav(Audio(b"\x01\x00" * 10, 16000)))) as w:
        assert (w.getnframes(), w.getframerate()) == (10, 16000)

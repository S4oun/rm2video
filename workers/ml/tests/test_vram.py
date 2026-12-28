import json
import threading
from collections.abc import Iterator
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from rm2v_ml import vram
from rm2v_ml.vram import MIB, GpuMemory, VramError


class FakeServer:
    """Answers from a table of routes and records what was posted.

    A route's value is the JSON answer, a list of answers to give in turn
    (the last one repeats), or an int status.
    """

    def __init__(self, routes: dict[str, object]) -> None:
        self.routes = routes
        self.posts: list[tuple[str, object]] = []
        fake = self

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self) -> None:
                self._answer()

            def do_POST(self) -> None:
                body = self.rfile.read(int(self.headers["Content-Length"]))
                fake.posts.append((self.path, json.loads(body)))
                self._answer()

            def _answer(self) -> None:
                answer = fake.routes.get(self.path, 404)
                if isinstance(answer, list):
                    answer = answer.pop(0) if len(answer) > 1 else answer[0]
                status = answer if isinstance(answer, int) else 200
                body = b"" if answer is None or status != 200 else json.dumps(answer).encode()
                self.send_response(status)
                if status == 302:
                    self.send_header("Location", "/elsewhere")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args: object) -> None:
                pass

        self.http = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.http.server_address[1]}"
        threading.Thread(target=self.http.serve_forever, args=(0.01,), daemon=True).start()


@pytest.fixture
def fake() -> Iterator:
    servers = []

    def start(routes: dict[str, object]) -> FakeServer:
        servers.append(FakeServer(routes))
        return servers[-1]

    yield start
    for s in servers:
        s.http.shutdown()
        s.http.server_close()


def stats(reserved_mib: int, kind: str = "cuda") -> dict:
    return {"devices": [{"type": kind, "torch_vram_total": reserved_mib * MIB}]}


IDLE = {"queue_running": [], "queue_pending": []}


def comfy(system_stats: object, queue: object = IDLE) -> dict[str, object]:
    return {"/queue": queue, "/free": None, "/system_stats": system_stats}


# POST /free only sets a flag, so the first answers still show the models.
def test_free_waits_until_the_memory_is_back(fake):
    server = fake(comfy([stats(6500), stats(6500), stats(40)]))
    assert vram.free_comfyui(server.url, poll=0) == 40
    assert server.posts == [("/free", {"unload_models": True, "free_memory": True})]


def test_free_times_out_if_the_memory_stays(fake):
    server = fake(comfy(stats(6500)))
    with pytest.raises(VramError, match="still holds 6500 MiB"):
        vram.free_comfyui(server.url, timeout=0.05, poll=0.01)


@pytest.mark.parametrize("key", ["queue_running", "queue_pending"])
def test_free_refuses_a_busy_comfyui(fake, key):
    server = fake(comfy(stats(6500), queue=IDLE | {key: [["job"]]}))
    with pytest.raises(VramError, match="still drawing"):
        vram.free_comfyui(server.url)
    assert server.posts == []


def test_ram_of_a_cpu_comfyui_is_not_vram(fake):
    assert vram.comfyui_reserved_mib(fake(comfy(stats(32000, "cpu"))).url) == 0


@pytest.mark.parametrize("answer", [500, 302, {"devices": "?"}, None, []])
def test_bad_stats_are_an_error(fake, answer):
    routes = {"/system_stats": [answer], "/elsewhere": stats(0)}
    with pytest.raises(VramError):
        vram.comfyui_reserved_mib(fake(routes).url)


def test_main_unloads_tts(fake, capsys):
    server = fake({"/v1/unload": {"status": "unloaded", "cuda_reserved_mib": 12.0}})
    assert vram.main(["tts", "--url", server.url]) == 0
    assert server.posts == [("/v1/unload", {})]
    assert "holds 12 MiB" in capsys.readouterr().out


def test_main_fails_when_the_gpu_is_still_full(fake, monkeypatch, capsys):
    server = fake(comfy(stats(0)))
    monkeypatch.setattr(vram, "wait_for_free", lambda *a: vram_error("only 100 of 8192 MiB free"))
    assert vram.main(["comfyui", "--url", server.url, "--min-free-mib", "5000"]) == 1
    assert "only 100" in capsys.readouterr().err


def vram_error(message: str) -> None:
    raise VramError(message)


def test_main_reports_a_server_that_is_down(fake, capsys):
    server = fake({})
    server.http.shutdown()
    server.http.server_close()
    assert vram.main(["comfyui", "--url", server.url]) == 1
    assert capsys.readouterr().err.startswith("rm2v-free: http://127.0.0.1")


@pytest.mark.parametrize(
    ("url", "ok"),
    [
        ("http://127.0.0.1:8188/", True),
        ("http://localhost:8188", True),
        ("http://[::1]:8188", True),
        ("http://192.168.0.5:8188", False),
        ("http://localhost.example.com", False),
        ("file:///etc/passwd", False),
        ("nonsense", False),
    ],
)
def test_only_local_urls_by_default(url, ok):
    if ok:
        assert vram.check_url(url) == url.rstrip("/")
    else:
        with pytest.raises(VramError):
            vram.check_url(url)


def test_remote_url_needs_the_flag():
    assert vram.check_url("http://192.168.0.5:8188", allow_remote=True)


def test_parse_gpu_memory():
    line = "NVIDIA GeForce RTX 2060 SUPER, 8192, 2405, 5600\n"
    assert vram.parse_gpu_memory(line) == [
        GpuMemory("NVIDIA GeForce RTX 2060 SUPER", 8192, 2405, 5600)
    ]
    for bad in ["", "garbage", "GPU, [N/A], 1, 2"]:
        with pytest.raises(VramError):
            vram.parse_gpu_memory(bad)


def test_wait_for_free():
    readings = [GpuMemory("gpu", 8192, 7000, 1192), GpuMemory("gpu", 8192, 1000, 7192)]
    assert vram.wait_for_free(6000, poll=0, read=lambda: [readings.pop(0)]).free_mib == 7192
    with pytest.raises(VramError, match="only 10 of 8192"):
        vram.wait_for_free(6000, timeout=0, read=lambda: [GpuMemory("gpu", 8192, 8182, 10)])

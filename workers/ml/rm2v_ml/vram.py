"""Hands the GPU from one local stage to the next: ComfyUI -> free -> TTS -> unload.

An 8 GB card cannot hold SDXL and the TTS model at once, so each stage must
give its memory back before the next one starts. Standard library only.

Run: python -m rm2v_ml.vram comfyui   (or: tts)
"""

from __future__ import annotations

import argparse
import ipaddress
import json
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass
from typing import Any

COMFYUI_URL = "http://127.0.0.1:8188"
TTS_URL = "http://127.0.0.1:8090"

MIB = 2**20
# A ComfyUI that dropped its models still keeps a few small buffers.
DEFAULT_MAX_RESERVED_MIB = 512
DEFAULT_TIMEOUT_SEC = 60.0
MAX_ANSWER_BYTES = 8 * MIB


class VramError(RuntimeError):
    """The GPU memory could not be read or released."""


@dataclass(frozen=True)
class GpuMemory:
    """One GPU as nvidia-smi sees it: every process counted, in MiB."""

    name: str
    total_mib: int
    used_mib: int
    free_mib: int


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """A redirect could lead off this machine, past check_url."""

    def redirect_request(self, *args: Any, **kwargs: Any) -> None:
        return None


# No proxies either: HTTP_PROXY must not see calls to localhost.
_opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect)


def check_url(url: str, allow_remote: bool = False) -> str:
    """Return url without a trailing slash, refusing hosts other than this machine."""
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https") or not parts.hostname:
        raise VramError(f"invalid URL {url!r}")
    try:
        local = ipaddress.ip_address(parts.hostname).is_loopback
    except ValueError:
        local = parts.hostname == "localhost"
    if not local and not allow_remote:
        raise VramError(f"{url} is not on this machine; pass --allow-remote if you mean it")
    return url.rstrip("/")


def call_json(url: str, body: dict[str, Any] | None = None, timeout: float = 10.0) -> Any:
    """GET url, or POST body as JSON. Returns the parsed answer, None if it is empty."""
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, headers={"Content-Type": "application/json"})
    try:
        with _opener.open(req, timeout=timeout) as resp:
            raw = resp.read(MAX_ANSWER_BYTES)
        return json.loads(raw) if raw.strip() else None
    except urllib.error.HTTPError as e:
        with e:
            detail = e.read(300).decode("utf-8", "replace")
        raise VramError(f"{url}: HTTP {e.code}: {detail}") from e
    except (OSError, ValueError) as e:  # refused, timed out, or not JSON
        raise VramError(f"{url}: {e}") from e


def gpu_memory(timeout: float = 10.0) -> list[GpuMemory]:
    """Read every GPU's memory from nvidia-smi."""
    cmd = [
        "nvidia-smi",
        "--query-gpu=name,memory.total,memory.used,memory.free",
        "--format=csv,noheader,nounits",
    ]
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout, check=True)
    except (OSError, subprocess.SubprocessError) as e:
        raise VramError(f"nvidia-smi: {e}") from e
    return parse_gpu_memory(out.stdout)


def parse_gpu_memory(csv: str) -> list[GpuMemory]:
    """Parse the CSV that gpu_memory asks nvidia-smi for."""
    gpus = []
    for line in csv.splitlines():
        if not line.strip():
            continue
        try:
            name, total, used, free = (field.strip() for field in line.rsplit(",", 3))
            gpus.append(GpuMemory(name, int(total), int(used), int(free)))
        except ValueError as e:
            raise VramError(f"nvidia-smi: unexpected line {line!r}") from e
    if not gpus:
        raise VramError("nvidia-smi: no GPU listed")
    return gpus


def comfyui_reserved_mib(url: str, timeout: float = 10.0) -> float:
    """GPU memory ComfyUI's torch allocator holds, from GET /system_stats."""
    stats = call_json(f"{url}/system_stats", timeout=timeout)
    try:
        # With --cpu ComfyUI reports the RAM here; that is not VRAM.
        cuda = [d for d in stats["devices"] if d["type"] == "cuda"]
        return sum(d["torch_vram_total"] for d in cuda) / MIB
    except (KeyError, TypeError) as e:
        raise VramError(f"{url}/system_stats: unexpected answer, is this ComfyUI?") from e


def free_comfyui(
    url: str = COMFYUI_URL,
    timeout: float = DEFAULT_TIMEOUT_SEC,
    max_reserved_mib: float = DEFAULT_MAX_RESERVED_MIB,
    poll: float = 0.5,
) -> float:
    """Make ComfyUI drop its models; returns the MiB its allocator still holds.

    POST /free only sets a flag that ComfyUI acts on once it is idle, so this
    refuses a busy server and then polls until the memory is really back.
    """
    queue = call_json(f"{url}/queue")
    if not isinstance(queue, dict):
        raise VramError(f"{url}/queue: unexpected answer, is this ComfyUI?")
    if queue.get("queue_running") or queue.get("queue_pending"):
        raise VramError("ComfyUI is still drawing; wait for its queue to empty")
    call_json(f"{url}/free", {"unload_models": True, "free_memory": True})

    deadline = time.monotonic() + timeout
    while (reserved := comfyui_reserved_mib(url)) > max_reserved_mib:
        if time.monotonic() >= deadline:
            raise VramError(
                f"ComfyUI still holds {reserved:.0f} MiB after {timeout:g}s "
                f"(limit {max_reserved_mib:g} MiB)"
            )
        time.sleep(poll)
    return reserved


def unload_tts(url: str = TTS_URL, timeout: float = DEFAULT_TIMEOUT_SEC) -> float:
    """Make the TTS worker drop its model; returns the MiB its allocator still holds."""
    answer = call_json(f"{url}/v1/unload", {}, timeout=timeout)
    try:
        return float(answer["cuda_reserved_mib"])
    except (KeyError, TypeError, ValueError) as e:
        raise VramError(f"{url}/v1/unload: unexpected answer, is this the TTS worker?") from e


def wait_for_free(
    min_free_mib: int,
    timeout: float = DEFAULT_TIMEOUT_SEC,
    poll: float = 0.5,
    read: Callable[[], list[GpuMemory]] = gpu_memory,
) -> GpuMemory:
    """Wait until the first GPU has min_free_mib free, whoever was using it."""
    deadline = time.monotonic() + timeout
    while (gpu := read()[0]).free_mib < min_free_mib:
        if time.monotonic() >= deadline:
            raise VramError(
                f"only {gpu.free_mib} of {gpu.total_mib} MiB free on {gpu.name}, "
                f"need {min_free_mib}; close other programs that use the GPU"
            )
        time.sleep(poll)
    return gpu


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("stage", choices=["comfyui", "tts"], help="the stage that just finished")
    parser.add_argument("--url", help=f"default: {COMFYUI_URL} or {TTS_URL}")
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT_SEC, help="seconds")
    parser.add_argument(
        "--max-reserved-mib",
        type=float,
        default=DEFAULT_MAX_RESERVED_MIB,
        help="comfyui: what its allocator may keep and still count as freed",
    )
    parser.add_argument(
        "--min-free-mib",
        type=int,
        default=0,
        help="also fail unless nvidia-smi shows this much free memory",
    )
    parser.add_argument("--allow-remote", action="store_true", help="accept a non-local --url")
    args = parser.parse_args(argv)
    try:
        default = COMFYUI_URL if args.stage == "comfyui" else TTS_URL
        url = check_url(args.url or default, args.allow_remote)
        if args.stage == "comfyui":
            held = free_comfyui(url, args.timeout, args.max_reserved_mib)
        else:
            held = unload_tts(url, args.timeout)
        print(f"{args.stage}: freed, its allocator holds {held:.0f} MiB")
        if args.min_free_mib > 0:
            gpu = wait_for_free(args.min_free_mib, args.timeout)
            print(f"{gpu.name}: {gpu.free_mib} of {gpu.total_mib} MiB free")
    except VramError as e:
        print(f"rm2v-free: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

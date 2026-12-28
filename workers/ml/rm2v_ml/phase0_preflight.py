"""Checks that this machine has everything Phase 0 needs. Downloads nothing.

Prints one line per component, then a MISSING list with the expected paths.
Run it with the Python of the TTS worker's environment: the qwen-tts check
looks at the interpreter that runs this script.

Run: python -m rm2v_ml.phase0_preflight --comfyui-dir <ComfyUI folder>
"""

from __future__ import annotations

import argparse
import importlib.util
import os
import re
import sys
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path

from rm2v_ml.tts_server import DEFAULT_MODEL
from rm2v_ml.vram import COMFYUI_URL, GpuMemory, VramError, call_json, check_url, gpu_memory

# "8 GB" cards report slightly different totals.
MIN_VRAM_MIB = 7680
# Real weights are hundreds of MiB; anything this small is an error page,
# a git-lfs pointer or an interrupted download.
MIN_WEIGHTS_BYTES = 2**20
WEIGHTS = (".safetensors", ".bin", ".ckpt", ".pt", ".pth")

CHECKPOINT_NAME = "waiIllustriousSDXL_v170.safetensors"
IPADAPTER_NAME = "ip-adapter-plus-face_sdxl_vit-h.safetensors"
CLIP_VISION_NAME = "CLIP-ViT-H-14-laion2B-s32B-b79K.safetensors"
NODE_NAME = "ComfyUI_IPAdapter_plus"
PRESET = "PLUS FACE (portraits)"

# IPAdapterUnifiedLoader finds its models by file name, so a renamed file
# counts as missing.
CHECKPOINT_RE = re.compile(r"wai.*illustrious.*v?17", re.IGNORECASE)
IPADAPTER_RE = re.compile(r"plus.face.sdxl.vit.h\.(safetensors|bin)$", re.IGNORECASE)
CLIP_VISION_RE = re.compile(r"ViT.H.14.*s32B.b79K\.(safetensors|bin)$", re.IGNORECASE)


@dataclass(frozen=True)
class Check:
    """The state of one component. expected says where it should be."""

    name: str
    ok: bool
    detail: str
    expected: str = ""


def check_gpu(read: Callable[[], list[GpuMemory]] = gpu_memory) -> Check:
    """An NVIDIA GPU with about 8 GB."""
    expected = f"NVIDIA GPU with at least {MIN_VRAM_MIB} MiB and nvidia-smi in PATH"
    try:
        gpu = read()[0]
    except VramError as e:
        return Check("GPU", False, str(e), expected)
    detail = f"{gpu.name}: {gpu.free_mib} of {gpu.total_mib} MiB free"
    return Check("GPU", gpu.total_mib >= MIN_VRAM_MIB, detail, expected)


def check_comfyui(url: str) -> Check:
    """A ComfyUI server that answers."""
    expected = f"ComfyUI running at {url}"
    try:
        stats = call_json(f"{url}/system_stats", timeout=5)
        version = stats["system"].get("comfyui_version", "unknown")
    except VramError as e:
        return Check("ComfyUI server", False, str(e), expected)
    except (KeyError, TypeError, AttributeError):
        return Check("ComfyUI server", False, "unexpected /system_stats answer", expected)
    return Check("ComfyUI server", True, f"version {version} at {url}")


def check_preset(url: str) -> Check:
    """The running ComfyUI offers the preset that keyframe_ref.json asks for."""
    name, expected = "IPAdapter preset", f'IPAdapterUnifiedLoader with preset "{PRESET}"'
    node = "IPAdapterUnifiedLoader"
    try:
        info = call_json(f"{url}/object_info/{node}", timeout=5)
        presets = info[node]["input"]["required"]["preset"][0]
    except VramError as e:
        return Check(name, False, str(e), expected)
    except (KeyError, TypeError, IndexError):
        return Check(name, False, f"the server has no {node} node", expected)
    if PRESET in presets:
        return Check(name, True, PRESET)
    return Check(name, False, f"the node offers {presets}", expected)


def check_weights(name: str, folder: Path, pattern: re.Pattern[str], file_name: str) -> Check:
    """A model file in folder, or below it, whose name matches pattern."""
    expected = str(folder / file_name)
    if not folder.is_dir():
        return Check(name, False, "no such folder", expected)
    small = ""
    for path in sorted(folder.rglob("*")):
        if path.suffix.lower() not in WEIGHTS or not pattern.search(path.name):
            continue
        if path.stat().st_size >= MIN_WEIGHTS_BYTES:
            return Check(name, True, path.relative_to(folder).as_posix())
        small = path.name
    if small:
        return Check(name, False, f"{small} is too small, an incomplete download?", expected)
    return Check(name, False, "not found", expected)


def check_node(custom_nodes: Path) -> Check:
    """The IPAdapter custom node; a zip from GitHub unpacks with a -main suffix."""
    expected = str(custom_nodes / NODE_NAME)
    if custom_nodes.is_dir():
        for path in sorted(custom_nodes.iterdir()):
            name = path.name.lower()
            if (
                name.startswith(NODE_NAME.lower())
                and not name.endswith(".disabled")
                and (path / "__init__.py").is_file()
            ):
                return Check(NODE_NAME, True, path.name)
    return Check(NODE_NAME, False, "not installed", expected)


def check_packages(find: Callable[[str], object | None] = importlib.util.find_spec) -> Check:
    """The TTS worker's packages in this interpreter. Finds them without importing."""
    missing = [
        dist for module, dist in (("qwen_tts", "qwen-tts"), ("torch", "torch")) if not find(module)
    ]
    if missing:
        detail = f"no {', '.join(missing)}"
        return Check("TTS packages", False, detail, f"importable by {sys.executable}")
    return Check("TTS packages", True, "qwen-tts, torch")


def hf_cache_dir(env: dict[str, str] | None = None) -> Path:
    """The Hugging Face cache, by the same variables huggingface_hub reads."""
    values = os.environ if env is None else env
    if cache := values.get("HF_HUB_CACHE"):
        return Path(cache).expanduser()
    if home := values.get("HF_HOME"):
        return Path(home).expanduser() / "hub"
    return Path.home() / ".cache" / "huggingface" / "hub"


def check_tts_weights(cache: Path, model: str) -> Check:
    """A complete snapshot of the TTS model in the Hugging Face cache."""
    name = f"TTS weights {model}"
    repo = cache / f"models--{model.replace('/', '--')}"
    expected = str(repo / "snapshots" / "<revision>" / "model.safetensors")
    if any(repo.glob("blobs/*.incomplete")):
        return Check(name, False, "a download was interrupted", expected)
    for snapshot in sorted(repo.glob("snapshots/*")):
        weights = [p for p in snapshot.glob("*.safetensors") if p.exists()]
        if (
            (snapshot / "config.json").exists()
            and weights
            and all(p.stat().st_size >= MIN_WEIGHTS_BYTES for p in weights)
        ):
            return Check(name, True, f"revision {snapshot.name}")
    return Check(name, False, "not in the cache", expected)


def report(checks: list[Check]) -> str:
    """The checks as text: every component, then what is missing and where it goes."""
    lines = [f"[{'ok' if c.ok else 'MISSING'}] {c.name}: {c.detail}" for c in checks]
    missing = [c for c in checks if not c.ok]
    if not missing:
        return "\n".join([*lines, "", "Phase 0 is ready."])
    lines += ["", f"MISSING ({len(missing)}):"]
    lines += [f"  - {c.name}\n      expected: {c.expected}" for c in missing]
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument(
        "--comfyui-dir",
        type=Path,
        default=os.environ.get("COMFYUI_DIR"),
        help="ComfyUI folder, the one with main.py; default: $COMFYUI_DIR",
    )
    parser.add_argument("--comfyui-url", default=COMFYUI_URL)
    parser.add_argument("--models-dir", type=Path, help="default: <comfyui-dir>/models")
    parser.add_argument("--custom-nodes-dir", type=Path, help="default: <comfyui-dir>/custom_nodes")
    parser.add_argument(
        "--checkpoint", help="exact checkpoint file name; default: any WAI-Illustrious v17"
    )
    parser.add_argument("--hf-cache", type=Path, default=hf_cache_dir())
    parser.add_argument("--tts-model", default=DEFAULT_MODEL)
    parser.add_argument("--allow-remote", action="store_true", help="accept a non-local URL")
    args = parser.parse_args(argv)
    if args.comfyui_dir is None:
        parser.error("--comfyui-dir is required (or set COMFYUI_DIR)")
    try:
        url = check_url(args.comfyui_url, args.allow_remote)
    except VramError as e:
        parser.error(str(e))

    models = args.models_dir or args.comfyui_dir / "models"
    checkpoint_re = CHECKPOINT_RE
    if args.checkpoint:
        checkpoint_re = re.compile(re.escape(args.checkpoint) + "$", re.IGNORECASE)
    server = check_comfyui(url)
    checks = [
        check_gpu(),
        server,
        check_weights(
            "Checkpoint WAI-Illustrious-SDXL v17",
            models / "checkpoints",
            checkpoint_re,
            args.checkpoint or CHECKPOINT_NAME,
        ),
        check_weights(
            "IPAdapter PLUS FACE SDXL", models / "ipadapter", IPADAPTER_RE, IPADAPTER_NAME
        ),
        check_weights(
            "CLIP Vision ViT-H", models / "clip_vision", CLIP_VISION_RE, CLIP_VISION_NAME
        ),
        check_node(args.custom_nodes_dir or args.comfyui_dir / "custom_nodes"),
        check_packages(),
        check_tts_weights(args.hf_cache, args.tts_model),
    ]
    if server.ok:  # a server that is down is reported once
        checks.append(check_preset(url))
    print(report(checks))
    return 0 if all(c.ok for c in checks) else 1


if __name__ == "__main__":
    sys.exit(main())

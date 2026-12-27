from pathlib import Path

import pytest

from rm2v_ml import phase0_preflight as pf
from rm2v_ml.vram import GpuMemory, VramError

URL = "http://127.0.0.1:8188"
SYSTEM_STATS = {"system": {"comfyui_version": "0.50.0"}, "devices": []}


def object_info(presets: list[str]) -> dict:
    return {"IPAdapterUnifiedLoader": {"input": {"required": {"preset": [presets]}}}}


def weights(path: Path, size: int = pf.MIN_WEIGHTS_BYTES) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(b"\0" * size)


def install(comfyui: Path, cache: Path) -> None:
    """Lay out everything Phase 0 needs, with tiny files."""
    weights(comfyui / "models" / "checkpoints" / pf.CHECKPOINT_NAME)
    weights(comfyui / "models" / "ipadapter" / pf.IPADAPTER_NAME)
    weights(comfyui / "models" / "clip_vision" / pf.CLIP_VISION_NAME)
    node = comfyui / "custom_nodes" / pf.NODE_NAME
    node.mkdir(parents=True)
    (node / "__init__.py").touch()
    snapshot = cache / "models--Qwen--Qwen3-TTS-12Hz-0.6B-CustomVoice" / "snapshots" / "abc"
    weights(snapshot / "model.safetensors")
    (snapshot / "config.json").write_text("{}")


@pytest.fixture
def machine(monkeypatch):
    """A GPU, a running ComfyUI and the TTS packages, without any of them."""
    answers = {
        f"{URL}/system_stats": SYSTEM_STATS,
        f"{URL}/object_info/IPAdapterUnifiedLoader": object_info([pf.PRESET]),
    }

    def call_json(url: str, timeout: float) -> object:
        if url not in answers:
            raise VramError(f"{url}: refused")
        return answers[url]

    gpu = pf.Check("GPU", True, "fake")
    monkeypatch.setattr(pf, "call_json", call_json)
    monkeypatch.setattr(pf, "check_gpu", lambda: gpu)
    monkeypatch.setattr(pf, "check_packages", lambda: pf.Check("TTS packages", True, "fake"))
    return answers


def run(tmp_path: Path, *extra: str) -> int:
    dirs = ["--comfyui-dir", str(tmp_path / "comfy"), "--hf-cache", str(tmp_path / "hub")]
    return pf.main([*dirs, *extra])


def test_complete_machine_is_ready(tmp_path, machine, capsys):
    install(tmp_path / "comfy", tmp_path / "hub")
    assert run(tmp_path) == 0
    out = capsys.readouterr().out
    assert "MISSING" not in out
    assert out.endswith("Phase 0 is ready.\n")


def test_empty_machine_lists_expected_paths(tmp_path, machine, capsys):
    machine.clear()
    assert run(tmp_path) == 1
    out = capsys.readouterr().out
    assert "MISSING (6):" in out
    models = tmp_path / "comfy" / "models"
    for path in [
        models / "checkpoints" / pf.CHECKPOINT_NAME,
        models / "ipadapter" / pf.IPADAPTER_NAME,
        models / "clip_vision" / pf.CLIP_VISION_NAME,
        tmp_path / "comfy" / "custom_nodes" / pf.NODE_NAME,
        tmp_path / "hub" / "models--Qwen--Qwen3-TTS-12Hz-0.6B-CustomVoice",
    ]:
        assert f"expected: {path}" in out


def test_checkpoint_flag_wants_that_file(tmp_path, machine):
    install(tmp_path / "comfy", tmp_path / "hub")
    assert run(tmp_path, "--checkpoint", "other.safetensors") == 1
    weights(tmp_path / "comfy" / "models" / "checkpoints" / "other.safetensors")
    assert run(tmp_path, "--checkpoint", "other.safetensors") == 0


def test_comfyui_dir_is_required(monkeypatch):
    monkeypatch.delenv("COMFYUI_DIR", raising=False)
    with pytest.raises(SystemExit):
        pf.main([])


@pytest.mark.parametrize(
    ("file_name", "size", "detail"),
    [
        ("waiIllustriousSDXL_v170.safetensors", 134, "too small"),
        ("waiIllustriousSDXL_v160.safetensors", pf.MIN_WEIGHTS_BYTES, "not found"),
        ("put_checkpoints_here", 0, "not found"),
    ],
)
def test_unusable_checkpoints(tmp_path, file_name, size, detail):
    weights(tmp_path / file_name, size)
    check = pf.check_weights("c", tmp_path, pf.CHECKPOINT_RE, pf.CHECKPOINT_NAME)
    assert not check.ok
    assert detail in check.detail


def test_checkpoint_in_a_subfolder_keeps_its_relative_name(tmp_path):
    weights(tmp_path / "sdxl" / "WAI-Illustrious-SDXL-v17.0.safetensors")
    check = pf.check_weights("c", tmp_path, pf.CHECKPOINT_RE, pf.CHECKPOINT_NAME)
    assert (check.ok, check.detail) == (True, "sdxl/WAI-Illustrious-SDXL-v17.0.safetensors")


@pytest.mark.parametrize(
    ("folder", "ok"),
    [
        ("ComfyUI_IPAdapter_plus", True),
        ("comfyui_ipadapter_plus-main", True),
        ("ComfyUI_IPAdapter_plus.disabled", False),
        ("ComfyUI-GGUF", False),
    ],
)
def test_node(tmp_path, folder, ok):
    (tmp_path / folder).mkdir()
    (tmp_path / folder / "__init__.py").touch()
    assert pf.check_node(tmp_path).ok is ok


def test_interrupted_tts_download_is_missing(tmp_path):
    install(tmp_path / "comfy", tmp_path)
    assert pf.check_tts_weights(tmp_path, pf.DEFAULT_MODEL).ok
    blob = tmp_path / "models--Qwen--Qwen3-TTS-12Hz-0.6B-CustomVoice" / "blobs" / "a.incomplete"
    weights(blob, 1)
    assert not pf.check_tts_weights(tmp_path, pf.DEFAULT_MODEL).ok


def test_preset_the_node_does_not_offer(machine):
    machine[f"{URL}/object_info/IPAdapterUnifiedLoader"] = object_info(["PLUS (high strength)"])
    assert not pf.check_preset(URL).ok
    machine[f"{URL}/object_info/IPAdapterUnifiedLoader"] = {}  # ComfyUI's answer without the node
    assert "no IPAdapterUnifiedLoader" in pf.check_preset(URL).detail


def test_gpu_needs_8_gb():
    assert pf.check_gpu(lambda: [GpuMemory("2060 SUPER", 8192, 0, 8192)]).ok
    assert not pf.check_gpu(lambda: [GpuMemory("2060", 6144, 0, 6144)]).ok


def test_packages():
    assert pf.check_packages(lambda name: object()).ok
    check = pf.check_packages(lambda name: None if name == "qwen_tts" else object())
    assert (check.ok, check.detail) == (False, "no qwen-tts")


def test_hf_cache_dir_follows_the_environment():
    assert pf.hf_cache_dir({"HF_HUB_CACHE": "/a", "HF_HOME": "/b"}) == Path("/a")
    assert pf.hf_cache_dir({"HF_HOME": "/b"}) == Path("/b/hub")
    assert pf.hf_cache_dir({}).parts[-2:] == ("huggingface", "hub")

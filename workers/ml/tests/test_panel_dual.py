"""panel_dual.json: two characters in one panel. The Go adapter does not use it yet."""

import json
from collections.abc import Iterator
from pathlib import Path

import pytest

from rm2v_ml.phase0_preflight import PRESET
from rm2v_ml.prompts import NO_TEXT_TOKENS

PATH = Path(__file__).resolve().parents[1] / "workflows" / "panel_dual.json"
PLACEHOLDERS = {
    "$checkpoint",
    "$width",
    "$height",
    "$seed",
    "$prompt_base",
    "$prompt_left",
    "$prompt_right",
    "$negative",
    "$ref_image_left",
    "$ref_image_right",
}
# Output slots of every node class in the graph.
OUTPUTS = {
    "AttentionCouplePPM": 1,
    "CLIPTextEncode": 1,
    "CheckpointLoaderSimple": 3,
    "ComfyMathExpression": 3,
    "ConditioningConcat": 1,
    "EmptyLatentImage": 1,
    "FeatherMask": 1,
    "IPAdapterAdvanced": 1,
    "IPAdapterUnifiedLoader": 2,
    "KSampler": 1,
    "LoadImage": 2,
    "MaskComposite": 1,
    "SaveImage": 0,
    "SolidMask": 1,
    "VAEDecode": 1,
}


@pytest.fixture
def graph() -> dict:
    return json.loads(PATH.read_text("utf-8"))


def only(graph: dict, class_type: str) -> dict:
    (node,) = (n for n in graph.values() if n["class_type"] == class_type)
    return node["inputs"]


def source(graph: dict, link: list, class_type: str) -> dict:
    """Inputs of the node a link points to, which must be of the given class."""
    node = graph[link[0]]
    assert node["class_type"] == class_type
    return node["inputs"]


def text(graph: dict, link: list) -> str:
    return source(graph, link, "CLIPTextEncode")["text"]


def ancestors(graph: dict, link: list) -> Iterator[str]:
    node = graph[link[0]]
    yield node["class_type"]
    for value in node["inputs"].values():
        if isinstance(value, list):
            yield from ancestors(graph, value)


def mask_row(graph: dict, value: object, width: int) -> object:
    """Evaluate the mask nodes as ComfyUI does, for one row of pixels."""
    if value == "$width":
        return width
    if not isinstance(value, list):
        return value
    node = graph[value[0]]
    inputs = {
        key: mask_row(graph, item, width)
        for key, item in node["inputs"].items()
        if key not in ("height", "expression")
    }
    match node["class_type"]:
        case "ComfyMathExpression":
            assert value[1] == 1, "sizes must use the INT output"
            names = {key.removeprefix("values."): item for key, item in inputs.items()}
            return int(eval(node["inputs"]["expression"], {"min": min}, names))  # own file
        case "SolidMask":
            assert inputs["width"] >= 1
            return [inputs["value"]] * inputs["width"]
        case "FeatherMask":
            row = list(inputs["mask"])
            assert inputs["left"] >= 0 and inputs["right"] >= 0
            left, right = min(inputs["left"], len(row)), min(inputs["right"], len(row))
            for x in range(left):
                row[x] *= (x + 1) / left
            for x in range(right):
                row[-(x + 1)] *= (x + 1) / right
            return row
        case "MaskComposite":
            assert inputs["operation"] == "add" and inputs["x"] >= 0
            row = list(inputs["destination"])
            for x, item in enumerate(inputs["source"], start=inputs["x"]):
                if x < len(row):
                    row[x] = min(1.0, row[x] + item)
            return row
    raise AssertionError(f"unexpected node in a mask: {node['class_type']}")


def test_placeholders(graph):
    values = [v for node in graph.values() for v in node["inputs"].values()]
    assert {v for v in values if isinstance(v, str) and v.startswith("$")} == PLACEHOLDERS


def test_links_point_to_existing_outputs(graph):
    for node_id, node in graph.items():
        assert node_id.isdecimal()
        for value in node["inputs"].values():
            if isinstance(value, list):
                target, slot = value
                assert target in graph
                assert 0 <= slot < OUTPUTS[graph[target]["class_type"]]


def test_one_save_image(graph):
    assert only(graph, "SaveImage")["filename_prefix"] == "rm2v_panel_dual"


def test_sampler(graph):
    sampler = only(graph, "KSampler")
    settings = {k: v for k, v in sampler.items() if not isinstance(v, list)}
    assert settings == {
        "seed": "$seed",
        "steps": 28,
        "cfg": 6.0,
        "sampler_name": "euler_ancestral",
        "scheduler": "normal",
        "denoise": 1.0,
    }
    # AttentionCouplePPM needs the same conditioning in the sampler and base_cond.
    assert sampler["positive"] == only(graph, "AttentionCouplePPM")["base_cond"]


def test_negative_forbids_bubbles_and_text(graph):
    concat = source(graph, only(graph, "KSampler")["negative"], "ConditioningConcat")
    assert text(graph, concat["conditioning_to"]) == "$negative"
    assert text(graph, concat["conditioning_from"]) == NO_TEXT_TOKENS


def test_model_patch_order(graph):
    """Loader -> left face -> right face -> attention couple -> sampler."""
    couple = source(graph, only(graph, "KSampler")["model"], "AttentionCouplePPM")
    right = source(graph, couple["model"], "IPAdapterAdvanced")
    left = source(graph, right["model"], "IPAdapterAdvanced")
    loader = source(graph, left["model"], "IPAdapterUnifiedLoader")
    source(graph, loader["model"], "CheckpointLoaderSimple")
    assert [n["class_type"] for n in graph.values()].count("IPAdapterAdvanced") == 2
    assert loader["preset"] == PRESET

    for adapter, image, mask in (
        (left, "$ref_image_left", "mask_1"),
        (right, "$ref_image_right", "mask_2"),
    ):
        assert source(graph, adapter["image"], "LoadImage")["image"] == image
        assert adapter["attn_mask"] == couple[mask]
        source(graph, adapter["ipadapter"], "IPAdapterUnifiedLoader")
        assert adapter["ipadapter"][1] == 1
        assert {k: v for k, v in adapter.items() if not isinstance(v, list)} == {
            "weight": 0.35,
            "start_at": 0.0,
            "end_at": 1.0,
            "weight_type": "linear",
            "combine_embeds": "concat",
            "embeds_scaling": "V only",
        }


def test_attention_couple_regions(graph):
    couple = only(graph, "AttentionCouplePPM")
    # The node counts regions by the keys that contain "cond": no extras allowed.
    assert set(couple) == {
        "model",
        "base_cond",
        "base_mask",
        "cond_1",
        "mask_1",
        "cond_2",
        "mask_2",
    }
    assert text(graph, couple["base_cond"]) == "$prompt_base"
    assert text(graph, couple["cond_1"]) == "$prompt_left"
    assert text(graph, couple["cond_2"]) == "$prompt_right"
    for mask in ("mask_1", "mask_2"):
        assert {"SolidMask", "FeatherMask", "MaskComposite"} <= set(ancestors(graph, couple[mask]))


def test_all_masks_have_the_frame_height(graph):
    solid = [n["inputs"] for n in graph.values() if n["class_type"] == "SolidMask"]
    assert {mask["height"] for mask in solid} == {"$height"}


@pytest.mark.parametrize("width", [16, 101, 768, 1024, 1344])
def test_masks_split_the_frame(graph, width):
    couple = only(graph, "AttentionCouplePPM")
    base, left, right = (
        mask_row(graph, couple[name], width) for name in ("base_mask", "mask_1", "mask_2")
    )
    assert base == [1.0] * width
    assert len(left) == len(right) == width
    # Outside the seam each side belongs to one character only.
    seam = min(32, width // 4)
    half = width // 2
    assert set(left[: half - seam]) == set(right[half + seam :]) == {1.0}
    assert set(right[: half - seam]) == set(left[half + seam :]) == {0.0}
    # Inside it one fades into the other around the center, without a gap.
    for x in range(half - seam, half + seam):
        assert left[x] > 0 and right[x] > 0
        assert left[x] + right[x] == pytest.approx(1 + 1 / (2 * seam))
    assert left[half - 1] == pytest.approx(right[half])

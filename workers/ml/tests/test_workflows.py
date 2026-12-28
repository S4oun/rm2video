import json
from collections.abc import Iterator
from pathlib import Path

import pytest

from rm2v_ml.phase0_preflight import PRESET
from rm2v_ml.prompts import NO_TEXT_TOKENS

WORKFLOWS = Path(__file__).resolve().parents[1] / "workflows"

# The rules of internal/adapters/comfyui/workflow.go (checkTemplate).
COMMON = {"$prompt", "$negative", "$checkpoint", "$seed", "$width", "$height"}
ALLOWED = {"charsheet": COMMON, "keyframe": COMMON, "keyframe_ref": COMMON | {"$ref_image"}}


def load(name: str) -> dict:
    return json.loads((WORKFLOWS / f"{name}.json").read_text("utf-8"))


def strings(value: object) -> Iterator[str]:
    if isinstance(value, dict):
        value = list(value.values())
    if isinstance(value, list):
        for item in value:
            yield from strings(item)
    elif isinstance(value, str):
        yield value


@pytest.mark.parametrize("name", sorted(ALLOWED))
def test_follows_the_go_adapter_rules(name):
    graph = load(name)
    # Every placeholder is used: a workflow that ignores the size or the
    # checkpoint would pass the adapter's check and draw the wrong picture.
    assert {s for s in strings(graph) if s.startswith("$")} == ALLOWED[name]
    assert [n["class_type"] for n in graph.values()].count("SaveImage") == 1


@pytest.mark.parametrize("name", sorted(ALLOWED))
def test_links_point_to_existing_nodes(name):
    graph = load(name)
    for node in graph.values():
        for value in node["inputs"].values():
            if isinstance(value, list):
                assert value[0] in graph


@pytest.mark.parametrize("name", sorted(ALLOWED))
def test_negative_forbids_bubbles_and_text(name):
    graph = load(name)
    sampler = next(n for n in graph.values() if n["class_type"] == "KSampler")
    concat = graph[sampler["inputs"]["negative"][0]]
    assert concat["class_type"] == "ConditioningConcat"
    texts = []
    for side in ("conditioning_to", "conditioning_from"):
        node = graph[concat["inputs"][side][0]]
        assert node["class_type"] == "CLIPTextEncode"
        texts.append(node["inputs"]["text"])
    assert texts == ["$negative", NO_TEXT_TOKENS]


def test_keyframe_ref_uses_plus_face():
    nodes = {n["class_type"]: n["inputs"] for n in load("keyframe_ref").values()}
    assert nodes["IPAdapterUnifiedLoader"]["preset"] == PRESET == "PLUS FACE (portraits)"
    assert nodes["IPAdapter"]["weight"] == 0.35
    assert nodes["IPAdapter"]["weight_type"] == "standard"

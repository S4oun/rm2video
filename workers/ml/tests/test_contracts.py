import copy
import json

import pytest

from rm2v_ml.contracts import CONTRACTS_DIR, errors

EXAMPLES = CONTRACTS_DIR / "examples"


def load(name):
    return json.loads((EXAMPLES / f"{name}.json").read_text(encoding="utf-8"))


@pytest.mark.parametrize("name", ["story_bible", "scenes"])
def test_examples_match_schema(name):
    assert errors(name, load(name)) == []


def test_unknown_tier_is_rejected():
    scenes = copy.deepcopy(load("scenes"))
    scenes[0]["shots"][0]["tier"] = "T9"
    errs = errors("scenes", scenes)
    assert any("0/shots/0/tier" in e for e in errs), errs


def test_extra_field_is_rejected():
    bible = copy.deepcopy(load("story_bible"))
    bible["characters"][0]["hair"] = "red"
    assert errors("story_bible", bible)

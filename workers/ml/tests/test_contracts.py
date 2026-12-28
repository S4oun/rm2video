import copy
import json

import pytest

from rm2v_ml.contracts import CONTRACTS_DIR, errors

EXAMPLES = CONTRACTS_DIR / "examples"


def load(name):
    return json.loads((EXAMPLES / f"{name}.json").read_text(encoding="utf-8"))


@pytest.mark.parametrize("name", ["story_bible", "scenes", "character_bible", "manga_chapter"])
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


def test_character_without_fixed_traits_is_rejected():
    bible = load("character_bible")
    del bible["characters"][1]["fixed_traits"]
    (err,) = errors("character_bible", bible)
    assert err.startswith("characters/1: ") and "fixed_traits" in err


@pytest.mark.parametrize(
    ("path", "target"),
    [
        ("characters/0", lambda bible: bible["characters"][0]),
        ("characters/0/fixed_traits", lambda bible: bible["characters"][0]["fixed_traits"]),
        ("<root>", lambda bible: bible),
    ],
)
def test_unknown_character_bible_field_is_rejected(path, target):
    bible = load("character_bible")
    target(bible)["mood"] = "calm"
    (err,) = errors("character_bible", bible)
    assert err.startswith(f"{path}: ") and "mood" in err


@pytest.mark.parametrize(
    ("path", "change"),
    [
        ("<root>", lambda chapter, page, panel: chapter.pop("chapter_id")),
        ("pages", lambda chapter, page, panel: chapter["pages"].clear()),
        ("pages/0/reading_dir", lambda chapter, page, panel: page.update(reading_dir="ttb")),
        ("pages/0/panels/0", lambda chapter, page, panel: panel.update(mood="calm")),
        ("pages/0/panels/0", lambda chapter, page, panel: panel.pop("sfx")),
        (
            "pages/0/panels/0/balloons/0/type",
            lambda chapter, page, panel: panel["balloons"][0].update(type="scream"),
        ),
        ("pages/0/panels/0/sfx/0", lambda chapter, page, panel: panel["sfx"][0].pop("text")),
        (
            "pages/0/panels/0/sfx/0/text",
            lambda chapter, page, panel: panel["sfx"][0].update(text=""),
        ),
        ("pages/0/panels/0/sfx/0", lambda chapter, page, panel: panel["sfx"][0].update(size=3)),
    ],
)
def test_bad_manga_chapter_is_rejected(path, change):
    chapter = load("manga_chapter")
    page = chapter["pages"][0]
    change(chapter, page, page["panels"][0])
    (err,) = errors("manga_chapter", chapter)
    assert err.startswith(f"{path}: "), err

import pytest

from rm2v_ml.prompts import BASE_NEGATIVE, NEGATIVE_NO_TEXT, merge_negative


def test_constant_holds_base_and_no_text_tokens_once() -> None:
    assert NEGATIVE_NO_TEXT == (
        "lowres, worst quality, bad anatomy, bad hands, extra fingers, text, watermark, "
        "signature, blurry, speech bubble, thought bubble, comic text, dialogue box, "
        "japanese text, english text, sfx, onomatopoeia"
    )
    tokens = NEGATIVE_NO_TEXT.split(", ")
    assert len(tokens) == len(set(tokens))


@pytest.mark.parametrize("base", ["", " , ", BASE_NEGATIVE, NEGATIVE_NO_TEXT])
def test_merge_of_known_tokens_is_the_constant(base: str) -> None:
    assert merge_negative(base) == NEGATIVE_NO_TEXT


@pytest.mark.parametrize(
    ("base", "extra", "want"),
    [
        ("monochrome, Text", "text, sfx", "monochrome, Text, sfx"),
        ("a,a ,  b  c", "b c,d,", "a, b c, d"),
        ("(text, logo:1.2), (text, sfx:1.1)", "text", "(text, logo:1.2), (text, sfx:1.1), text"),
    ],
)
def test_merge_keeps_order_and_drops_repeats(base: str, extra: str, want: str) -> None:
    assert merge_negative(base, extra) == want

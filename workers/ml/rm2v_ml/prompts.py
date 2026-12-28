"""Negative prompt that keeps the image model from drawing bubbles and text.

Bubbles and captions are drawn by manga_page.py, so any lettering made by the
model is garbage. The Go adapter sends BASE_NEGATIVE as $negative; the graphs
in workflows/ append the NO_TEXT_TOKENS themselves, as a literal in a second
CLIPTextEncode node (tests keep it equal to this module). Code that fills
$negative on its own for other graphs can pass NEGATIVE_NO_TEXT instead.
"""

from __future__ import annotations

# Same as negativePrompt in internal/adapters/comfyui/workflow.go.
BASE_NEGATIVE = (
    "lowres, worst quality, bad anatomy, bad hands, extra fingers, text, watermark, "
    "signature, blurry"
)
NO_TEXT_TOKENS = (
    "speech bubble, thought bubble, comic text, dialogue box, japanese text, english text, "
    "sfx, onomatopoeia"
)
NEGATIVE_NO_TEXT = f"{BASE_NEGATIVE}, {NO_TEXT_TOKENS}"


def _tokens(prompt: str) -> list[str]:
    """Split by commas, except inside parentheses: "(a, b:1.2)" is one token."""
    parts = [""]
    depth = 0
    for char in prompt:
        if char == "," and depth == 0:
            parts.append("")
            continue
        depth = max(0, depth + (char == "(") - (char == ")"))
        parts[-1] += char
    return [token for part in parts if (token := " ".join(part.split()))]


def merge_negative(base: str, extra: str = NEGATIVE_NO_TEXT) -> str:
    """Append the tokens of extra to base, dropping repeats regardless of case."""
    unique: dict[str, str] = {}
    for token in _tokens(base) + _tokens(extra):
        unique.setdefault(token.casefold(), token)
    return ", ".join(unique.values())

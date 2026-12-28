"""Composes manga pages: panel images on a grid, speech bubbles, caption boxes.

The input is a JSON file, image paths are relative to it (or to --images-dir):

    {"pages": [{"panels": [{
        "image": "panel-1.png",
        "narration": ["..."],
        "dialogue": [{"speaker": "...", "text": "...", "side": "left"}]
    }]}]}

A page holds 1 to 4 panels, given in reading order: top to bottom and LEFT TO
RIGHT inside a row. This differs from Japanese manga (see reading_order.py),
because the text is Russian or English. Speaker names are not printed.

"side" is optional: "left" or "right" puts the bubble on that side of the
panel, with the tail leaning towards the panel's middle. Without it bubbles
alternate sides by their position in the list; a "side" on one bubble does not
move the others.

Run: python -m rm2v_ml.manga_page --spec pages.json --out DIR
"""

from __future__ import annotations

import argparse
import json
import math
import sys
import unicodedata
from collections.abc import Callable
from dataclasses import dataclass
from functools import cache
from pathlib import Path
from typing import Literal

from PIL import Image, ImageDraw, ImageFont, ImageOps

DEFAULT_WIDTH = 1240
DEFAULT_HEIGHT = 1754
MIN_PAGE_SIDE = 200

# Panels per row, top to bottom, by the number of panels on the page.
GRIDS: dict[int, tuple[int, ...]] = {1: (1,), 2: (1, 1), 3: (1, 2), 4: (2, 2)}

# Pillow looks these names up in the system font folders. All have Cyrillic.
SYSTEM_FONTS = (
    "arial.ttf",
    "segoeui.ttf",
    "times.ttf",
    "DejaVuSans.ttf",
    "LiberationSans-Regular.ttf",
    "NotoSans-Regular.ttf",
    "Arial.ttf",
)

BLACK = (0, 0, 0)
WHITE = (255, 255, 255)

CAPTION_WIDTH = 0.7  # widest caption, as a share of the usable panel width
BUBBLE_WIDTH = 0.62
# Text shrinks to stay in the top part of the panel, and covers more of the
# art only when even the smallest font does not fit there.
TEXT_HEIGHT_BUDGETS = (0.5, 1.0)

Font = ImageFont.FreeTypeFont | ImageFont.ImageFont
FontLoader = Callable[[int], Font]
Side = Literal["left", "right"]


class MangaPageError(Exception):
    """The page cannot be composed: bad spec, image, font or too much text."""


@dataclass(frozen=True)
class Rect:
    """Pixel box; right and bottom are exclusive."""

    left: int
    top: int
    right: int
    bottom: int

    @property
    def width(self) -> int:
        return self.right - self.left

    @property
    def height(self) -> int:
        return self.bottom - self.top

    def inset(self, by: int) -> Rect:
        return Rect(self.left + by, self.top + by, self.right - by, self.bottom - by)


@dataclass(frozen=True)
class Dialogue:
    text: str
    speaker: str = ""
    side: Side | None = None  # None: placed automatically


@dataclass(frozen=True)
class PanelSpec:
    image: Path
    narration: tuple[str, ...] = ()
    dialogue: tuple[Dialogue, ...] = ()


@dataclass(frozen=True)
class PageSpec:
    panels: tuple[PanelSpec, ...]


@dataclass(frozen=True)
class PageStyle:
    """Sizes in pixels, proportional to the page."""

    width: int
    height: int
    margin: int
    gutter: int
    border: int
    outline: int
    font_max: int
    font_min: int

    @classmethod
    def for_page(cls, width: int, height: int) -> PageStyle:
        if min(width, height) < MIN_PAGE_SIDE:
            raise MangaPageError(
                f"page {width}x{height} is too small, each side must be at least {MIN_PAGE_SIDE}"
            )
        unit = min(width, height)
        font_min = max(8, round(unit * 0.0115))
        return cls(
            width=width,
            height=height,
            margin=round(unit * 0.04),
            gutter=round(unit * 0.016),
            border=max(1, round(unit * 0.004)),
            outline=max(1, round(unit * 0.0025)),
            font_max=max(font_min, round(unit * 0.024)),
            font_min=font_min,
        )


@dataclass(frozen=True)
class Overlay:
    """A placed caption or bubble. rect covers everything drawn, tail included."""

    rect: Rect
    lines: tuple[str, ...]
    font_size: int
    is_bubble: bool
    tail_height: int = 0
    tail_shift: int = 0  # horizontal offset of the tail's tip from its base

    @property
    def body(self) -> Rect:
        r = self.rect
        return Rect(r.left, r.top, r.right, r.bottom - self.tail_height)


# --- Spec -------------------------------------------------------------------


def _object(value: object, where: str) -> dict[str, object]:
    if not isinstance(value, dict):
        raise MangaPageError(f"{where}: expected an object")
    return value


def _list(value: object, where: str) -> list[object]:
    if not isinstance(value, list):
        raise MangaPageError(f"{where}: expected a list")
    return value


def _string(value: object, where: str) -> str:
    if not isinstance(value, str):
        raise MangaPageError(f"{where}: expected a string")
    # Decomposed letters (и + breve) render badly without a shaping engine.
    return unicodedata.normalize("NFC", value).strip()


def _parse_side(line: dict[str, object], where: str) -> Side | None:
    if "side" not in line:
        return None
    value = line["side"]
    if value == "left":
        return "left"
    if value == "right":
        return "right"
    raise MangaPageError(f'{where}: expected "left" or "right", got {value!r}')


def _parse_panel(value: object, images_dir: Path, where: str) -> PanelSpec:
    raw = _object(value, where)
    name = raw.get("image")
    if not isinstance(name, str) or not name:
        raise MangaPageError(f"{where}.image: expected a file name")
    image = images_dir / name
    if not image.is_file():
        raise MangaPageError(f"{where}.image: file not found: {image}")

    narration = [
        _string(text, f"{where}.narration[{i}]")
        for i, text in enumerate(_list(raw.get("narration", []), f"{where}.narration"))
    ]
    dialogue: list[Dialogue] = []
    for i, item in enumerate(_list(raw.get("dialogue", []), f"{where}.dialogue")):
        at = f"{where}.dialogue[{i}]"
        line = _object(item, at)
        text = _string(line.get("text"), f"{at}.text")
        speaker = _string(line.get("speaker", ""), f"{at}.speaker")
        dialogue.append(Dialogue(text, speaker, _parse_side(line, f"{at}.side")))
    return PanelSpec(
        image,
        tuple(text for text in narration if text),
        tuple(line for line in dialogue if line.text),
    )


def load_spec(path: Path, images_dir: Path | None = None) -> list[PageSpec]:
    """Read and validate the whole spec, including that every image exists."""
    try:
        data: object = json.loads(path.read_text(encoding="utf-8-sig"))
    except (OSError, ValueError) as e:
        raise MangaPageError(f"read spec {path}: {e}") from e

    pages: list[PageSpec] = []
    raw_pages = _list(_object(data, "spec").get("pages"), "pages")
    if not raw_pages:
        raise MangaPageError("pages: at least one page is required")
    for i, raw_page in enumerate(raw_pages):
        where = f"pages[{i}]"
        panels = _list(_object(raw_page, where).get("panels"), f"{where}.panels")
        _check_panel_count(len(panels), f"{where}.panels")
        pages.append(
            PageSpec(
                tuple(
                    _parse_panel(panel, images_dir or path.parent, f"{where}.panels[{j}]")
                    for j, panel in enumerate(panels)
                )
            )
        )
    return pages


def _check_panel_count(count: int, where: str) -> None:
    if count not in GRIDS:
        raise MangaPageError(f"{where}: a page holds 1 to {max(GRIDS)} panels, got {count}")


# --- Layout -----------------------------------------------------------------


def _split(start: int, end: int, parts: int, gap: int) -> list[tuple[int, int]]:
    """Split [start, end) into equal parts; the last one takes the remainder."""
    size = (end - start - gap * (parts - 1)) // parts
    spans = [(start + i * (size + gap), start + i * (size + gap) + size) for i in range(parts)]
    spans[-1] = (spans[-1][0], end)
    return spans


def layout_panels(count: int, style: PageStyle) -> list[Rect]:
    """Panel boxes, borders included, in reading order (left to right in a row)."""
    _check_panel_count(count, "panels")
    grid = GRIDS[count]
    page = Rect(0, 0, style.width, style.height).inset(style.margin)
    return [
        Rect(left, top, right, bottom)
        for columns, (top, bottom) in zip(
            grid, _split(page.top, page.bottom, len(grid), style.gutter), strict=True
        )
        for left, right in _split(page.left, page.right, columns, style.gutter)
    ]


# --- Text -------------------------------------------------------------------


def font_loader(path: Path | None = None) -> FontLoader:
    """Return a function giving the font at a size.

    Without a path the first available system font is used. If there is none,
    Pillow's bundled font is the last resort: it may lack Cyrillic, in which
    case letters come out as boxes, so a warning is printed.
    """
    source: str | None = None
    if path is not None:
        try:
            ImageFont.truetype(str(path), 10)
        except OSError as e:
            raise MangaPageError(f"load font {path}: {e}") from e
        source = str(path)
    else:
        for name in SYSTEM_FONTS:
            try:
                source = str(ImageFont.truetype(name, 10).path)
                break
            except OSError:
                continue
        else:
            print(
                "warning: no system font found, Pillow's default may lack Cyrillic; use --font",
                file=sys.stderr,
            )

    @cache
    def load(size: int) -> Font:
        return ImageFont.load_default(size) if source is None else ImageFont.truetype(source, size)

    return load


def wrap_text(text: str, font: Font, max_width: float) -> list[str]:
    """Wrap by words so that no line is wider than max_width.

    Line breaks in the text are kept. A word that is too long for a line of
    its own is broken between letters.
    """
    lines: list[str] = []
    for paragraph in text.splitlines():
        line = ""
        for word in paragraph.split():
            candidate = f"{line} {word}" if line else word
            if font.getlength(candidate) <= max_width:
                line = candidate
                continue
            if line:
                lines.append(line)
            line = ""
            for char in word:
                if font.getlength(line + char) > max_width:
                    if not line:
                        raise MangaPageError(f"a line of {max_width:.0f} px cannot hold {char!r}")
                    lines.append(line)
                    line = ""
                line += char
        if line:
            lines.append(line)
    return lines


def _line_height(font: Font) -> int:
    if isinstance(font, ImageFont.FreeTypeFont):
        ascent, descent = font.getmetrics()
        return ascent + descent
    return round(font.getbbox("Ag")[3])


def _padding(font_size: int) -> tuple[int, int]:
    """Horizontal and vertical space between the outline and the text.

    Enough to keep text out of the bubble's rounded corners (radius = font size).
    """
    return round(font_size * 0.75), round(font_size * 0.5)


def _stack_overlays(panel: PanelSpec, area: Rect, load: FontLoader, size: int) -> list[Overlay]:
    """Stack all text of the panel from the top of area, ignoring its bottom.

    One item per level, so nothing can overlap: captions on the left, then
    bubbles alternating sides, starting opposite the captions. A bubble with an
    explicit side goes there and still counts as one step of the alternation.
    """
    font = load(size)
    line_height = _line_height(font)
    pad_x, pad_y = _padding(size)
    gap = max(2, size // 3)
    items: list[tuple[str, bool, Side | None]] = [(text, False, None) for text in panel.narration]
    items += [(line.text, True, line.side) for line in panel.dialogue]

    overlays: list[Overlay] = []
    top = area.top
    auto_right = bool(panel.narration)
    for text, is_bubble, side in items:
        share = BUBBLE_WIDTH if is_bubble else CAPTION_WIDTH
        lines = wrap_text(text, font, int(area.width * share) - 2 * pad_x)
        text_width = math.ceil(max(font.getlength(line) for line in lines))
        # A one-letter bubble still needs a straight bottom edge for the tail.
        width = max(text_width + 2 * pad_x, 3 * size if is_bubble else 0)
        tail = round(size * 0.7) if is_bubble else 0
        height = len(lines) * line_height + 2 * pad_y + tail

        on_right = auto_right if side is None else side == "right"
        left = area.right - width if is_bubble and on_right else area.left
        shift = 0
        if is_bubble:
            shift = round(size * 0.5) * (-1 if on_right else 1)  # towards the panel's middle
            auto_right = not auto_right
        overlays.append(
            Overlay(
                Rect(left, top, left + width, top + height),
                tuple(lines),
                size,
                is_bubble,
                tail,
                shift,
            )
        )
        top += height + gap
    return overlays


def place_overlays(
    panel: PanelSpec, box: Rect, style: PageStyle, load: FontLoader
) -> list[Overlay]:
    """Place the panel's text inside its border with the largest font that fits."""
    if not panel.narration and not panel.dialogue:
        return []
    area = box.inset(style.border + style.gutter // 2)
    for budget in TEXT_HEIGHT_BUDGETS:
        limit = area.top + area.height * budget
        for size in range(style.font_max, style.font_min - 1, -1):
            overlays = _stack_overlays(panel, area, load, size)
            if overlays[-1].rect.bottom <= limit:
                return overlays
    raise MangaPageError(
        f"too much text for the panel with {panel.image.name}: it does not fit "
        f"even at {style.font_min} px; shorten it or move some to another panel"
    )


# --- Drawing ----------------------------------------------------------------


def _load_image(path: Path, size: tuple[int, int]) -> Image.Image:
    """Load an image and scale it to cover size, cropping around the center."""
    try:
        with Image.open(path) as source:
            rgba = ImageOps.exif_transpose(source).convert("RGBA")
    except (OSError, Image.DecompressionBombError) as e:
        raise MangaPageError(f"read image {path}: {e}") from e
    flat = Image.new("RGBA", rgba.size, WHITE)
    flat.alpha_composite(rgba)
    return ImageOps.fit(flat.convert("RGB"), size, Image.Resampling.LANCZOS)


def _draw_overlay(
    draw: ImageDraw.ImageDraw, overlay: Overlay, load: FontLoader, outline: int
) -> None:
    body, size = overlay.body, overlay.font_size
    font = load(size)
    corners = (body.left, body.top, body.right - 1, body.bottom - 1)
    middle = (body.left + body.right) // 2
    if overlay.is_bubble:
        draw.rounded_rectangle(corners, size, fill=WHITE, outline=BLACK, width=outline)
        half = size // 3
        base = body.bottom - outline
        left, right = (middle - half, base), (middle + half, base)
        # The tip is a line join, keep its thickness inside rect.
        tip = (middle + overlay.tail_shift, overlay.rect.bottom - 1 - outline)
        draw.polygon((left, tip, right), fill=WHITE)
        draw.line((left, tip, right), fill=BLACK, width=outline, joint="curve")
    else:
        draw.rectangle(corners, fill=WHITE, outline=BLACK, width=outline)

    pad_x, pad_y = _padding(size)
    y = body.top + pad_y
    for line in overlay.lines:
        x = middle - font.getlength(line) / 2 if overlay.is_bubble else body.left + pad_x
        draw.text((x, y), line, font=font, fill=BLACK)
        y += _line_height(font)


def render_page(page: PageSpec, style: PageStyle, load: FontLoader) -> Image.Image:
    canvas = Image.new("RGB", (style.width, style.height), WHITE)
    draw = ImageDraw.Draw(canvas)
    for panel, box in zip(page.panels, layout_panels(len(page.panels), style), strict=True):
        overlays = place_overlays(panel, box, style, load)
        inner = box.inset(style.border)
        draw.rectangle((box.left, box.top, box.right - 1, box.bottom - 1), fill=BLACK)
        canvas.paste(_load_image(panel.image, (inner.width, inner.height)), (inner.left, inner.top))
        for overlay in overlays:
            _draw_overlay(draw, overlay, load, style.outline)
    return canvas


def render_pages(
    pages: list[PageSpec], out_dir: Path, style: PageStyle, load: FontLoader
) -> list[Path]:
    """Write page-01.png, page-02.png, ... and return their paths."""
    targets = [out_dir / f"page-{i:02d}.png" for i in range(1, len(pages) + 1)]
    sources = {panel.image.resolve() for page in pages for panel in page.panels}
    for target in targets:
        if target.resolve() in sources:
            raise MangaPageError(f"{target} is an input image, choose another --out")
    try:
        out_dir.mkdir(parents=True, exist_ok=True)
        for page, target in zip(pages, targets, strict=True):
            render_page(page, style, load).save(target)
    except OSError as e:
        raise MangaPageError(f"write pages to {out_dir}: {e}") from e
    return targets


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--spec", type=Path, required=True, help="JSON file describing the pages")
    parser.add_argument("--out", type=Path, required=True, help="folder for page-NN.png")
    parser.add_argument("--width", type=int, default=DEFAULT_WIDTH)
    parser.add_argument("--height", type=int, default=DEFAULT_HEIGHT)
    parser.add_argument("--images-dir", type=Path, help="default: the folder of --spec")
    parser.add_argument(
        "--font", type=Path, help="TrueType/OpenType file; default: a system font with Cyrillic"
    )
    args = parser.parse_args(argv)
    try:
        style = PageStyle.for_page(args.width, args.height)
        pages = load_spec(args.spec, args.images_dir)
        written = render_pages(pages, args.out, style, font_loader(args.font))
    except MangaPageError as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    for path in written:
        print(path)
    return 0


if __name__ == "__main__":
    sys.exit(main())

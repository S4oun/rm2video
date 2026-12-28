"""Composes manga pages: panel images on a grid, bubbles, captions, sound effects.

The input is a JSON file, image paths are relative to it (or to --images-dir):

    {"pages": [{"panels": [{
        "image": "panel-1.png",
        "narration": ["..."],
        "dialogue": [{"speaker": "...", "text": "...", "side": "left"}],
        "sfx": ["..."]
    }]}]}

A page holds 1 to 4 panels, given in reading order: top to bottom and, by
default, LEFT TO RIGHT inside a row. This differs from Japanese manga (see
reading_order.py), because the text is Russian or English. Speaker names are
not printed.

Optional page fields, next to "panels"; each has a command line flag that sets
the value for pages without the field:

    "reading_direction": "ltr" (default) or "rtl": rows go right to left, and
        automatic text prefers right corners.
    "layout": "grid" (default) or "webtoon": 1 to 16 full-width panels in one
        vertical strip. Its height follows from the images, not from --height.
    "style": "none" (default), "bw_screentone" or "color": the screentone.py
        filter for the art; borders and text are drawn over it and stay crisp.

A narration item is a string or {"text": "...", "position": "bottom-left"}.
"position" is optional for narration and dialogue and names a corner of the
panel: top-left, top-right, bottom-left or bottom-right. It is always honoured.

"side" is optional for dialogue: "left" or "right" keeps the bubble on that
side of the panel, top or bottom is chosen automatically. The tail leans
towards the panel's middle, and points up from a bubble in a bottom corner.
"side" must agree with "position" if both are set.

Text without a position goes to the corner where it hides the least art, see
PanelArt. Equal corners are taken from top-left on (top-right in "rtl"); bubbles
prefer to alternate sides by their place in the list, and a "side" on one of
them does not change the preference of the others.

"sfx" is optional: null, a string, or a list of strings and objects {"text",
"style", "anchor", "position"}, which includes the items of manga_chapter in
/contracts. "position", or else an "anchor" that names a corner, pins the sound
effect; any other anchor means automatic placement, "style" is ignored. Sound
effects are placed last and never cover captions or bubbles, see place_sfx.

Run: python -m rm2v_ml.manga_page --spec pages.json --out DIR
"""

from __future__ import annotations

import argparse
import json
import math
import sys
import unicodedata
from collections.abc import Callable, Sequence
from dataclasses import dataclass, replace
from functools import cache
from itertools import accumulate
from pathlib import Path
from typing import Literal, TypeVar, get_args

from PIL import Image, ImageDraw, ImageFilter, ImageFont, ImageOps

from rm2v_ml.screentone import apply_screentone

DEFAULT_WIDTH = 1240
DEFAULT_HEIGHT = 1754
MIN_PAGE_SIDE = 200

# Panels per row, top to bottom, by the number of panels on the page.
GRIDS: dict[int, tuple[int, ...]] = {1: (1,), 2: (1, 1), 3: (1, 2), 4: (2, 2)}

MAX_WEBTOON_PANELS = 16
# Height of a webtoon panel's art as a share of its width. Images inside these
# limits are shown whole, more extreme ones are cropped to the nearest limit.
WEBTOON_MIN_RATIO = 1 / 3
WEBTOON_MAX_RATIO = 3.0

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
# For sound effects. Without any of these the regular font is thickened.
BOLD_SYSTEM_FONTS = (
    "arialbd.ttf",
    "segoeuib.ttf",
    "seguisb.ttf",
    "DejaVuSans-Bold.ttf",
    "LiberationSans-Bold.ttf",
    "NotoSans-Bold.ttf",
    "Arial Bold.ttf",
)

BLACK = (0, 0, 0)
WHITE = (255, 255, 255)

CAPTION_WIDTH = 0.7  # widest caption, as a share of the usable panel width
BUBBLE_WIDTH = 0.62
# Text shrinks to take at most this share of the panel's height, and covers more
# of the art only when even the smallest font does not fit there.
TEXT_HEIGHT_BUDGETS = (0.5, 1.0)

SFX_FONT_SCALE = 1.8  # largest sound effect, relative to the largest dialogue font
SFX_GRID_STEPS = 8  # places tried for a sound effect along each side of the panel

# Automatic placement: the cost of covering a box is a weighted sum of these
# measures, each from 0 to 1. See PanelArt.
WEIGHT_EDGES = 1.0
WEIGHT_INK = 0.5
WEIGHT_DETAIL = 0.5
WEIGHT_HEAD = 1.2
# Added for each pair of automatic items that would be read in the wrong order.
WEIGHT_ORDER = 0.4
# Added per step down an item's list of preferred corners: only breaks near ties.
WEIGHT_PREFERENCE = 0.02

ANALYSIS_WIDTH = 160  # small enough to average screentone dots into greys
INK_LUMINANCE = 80  # darker pixels count as ink
# Portrait and waist-up shots have the head here: shares of the panel's
# width (left, right) and height (top, bottom).
HEAD_ZONE_X = (0.25, 0.75)
HEAD_ZONE_Y = (0.02, 0.45)
# Contrast below these levels (of 255) is noise, not art.
EDGE_FLOOR = 2.0
DETAIL_FLOOR = 4.0

BEAM_WIDTH = 16  # partial placements kept while searching for the cheapest one

Font = ImageFont.FreeTypeFont | ImageFont.ImageFont
FontLoader = Callable[[int], Font]
Side = Literal["left", "right"]
Position = Literal["top-left", "top-right", "bottom-left", "bottom-right"]
POSITIONS: tuple[Position, ...] = get_args(Position)
RIGHT_FIRST: tuple[Position, ...] = ("top-right", "top-left", "bottom-right", "bottom-left")
ReadingDirection = Literal["ltr", "rtl"]
READING_DIRECTIONS: tuple[ReadingDirection, ...] = get_args(ReadingDirection)
Layout = Literal["grid", "webtoon"]
LAYOUTS: tuple[Layout, ...] = get_args(Layout)
ArtStyle = Literal["none", "bw_screentone", "color"]
ART_STYLES: tuple[ArtStyle, ...] = get_args(ArtStyle)
_Choice = TypeVar("_Choice", bound=str)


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

    def moved(self, dx: int, dy: int) -> Rect:
        return Rect(self.left + dx, self.top + dy, self.right + dx, self.bottom + dy)


@dataclass(frozen=True)
class Narration:
    text: str
    position: Position | None = None  # None: placed automatically


@dataclass(frozen=True)
class Dialogue:
    text: str
    speaker: str = ""
    side: Side | None = None  # None: placed automatically
    position: Position | None = None  # wins over side


@dataclass(frozen=True)
class Sfx:
    text: str
    position: Position | None = None  # None: placed automatically


@dataclass(frozen=True)
class PanelSpec:
    image: Path
    narration: tuple[Narration | str, ...] = ()  # a string has no position
    dialogue: tuple[Dialogue, ...] = ()
    sfx: tuple[Sfx | str, ...] = ()  # a string has no position


@dataclass(frozen=True)
class PageSpec:
    panels: tuple[PanelSpec, ...]
    reading_direction: ReadingDirection = "ltr"
    layout: Layout = "grid"
    style: ArtStyle = "none"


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
    position: Position  # the corner it was stacked from
    tail_height: int = 0
    tail_shift: int = 0  # horizontal offset of the tail's tip from its base

    @property
    def tail_up(self) -> bool:
        """Below a bottom bubble there is only the panel's border."""
        return self.position.startswith("bottom")

    @property
    def body(self) -> Rect:
        r = self.rect
        if self.tail_up:
            return Rect(r.left, r.top + self.tail_height, r.right, r.bottom)
        return Rect(r.left, r.top, r.right, r.bottom - self.tail_height)


@dataclass(frozen=True)
class SfxOverlay:
    """A placed sound effect. rect covers everything drawn, outline included."""

    rect: Rect
    text: str
    font_size: int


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


def _parse_position(item: dict[str, object], where: str) -> Position | None:
    if "position" not in item:
        return None
    value = item["position"]
    for position in POSITIONS:
        if value == position:
            return position
    raise MangaPageError(f"{where}: expected one of {', '.join(POSITIONS)}, got {value!r}")


def _side_of(position: Position) -> Side:
    return "left" if position.endswith("left") else "right"


def _parse_narration(value: object, where: str) -> Narration:
    if isinstance(value, str):
        return Narration(_string(value, where))
    if not isinstance(value, dict):
        raise MangaPageError(f"{where}: expected a string or an object")
    unknown = sorted(set(value) - {"text", "position"})
    if unknown:
        raise MangaPageError(f"{where}.{unknown[0]}: unknown field, expected text or position")
    text = _string(value.get("text"), f"{where}.text")
    return Narration(text, _parse_position(value, f"{where}.position"))


def _parse_dialogue(value: object, where: str) -> Dialogue:
    line = _object(value, where)
    text = _string(line.get("text"), f"{where}.text")
    speaker = _string(line.get("speaker", ""), f"{where}.speaker")
    side = _parse_side(line, f"{where}.side")
    position = _parse_position(line, f"{where}.position")
    if side is not None and position is not None and _side_of(position) != side:
        raise MangaPageError(f'{where}.position: "{position}" contradicts side "{side}"')
    return Dialogue(text, speaker, side, position)


def _parse_sfx_item(value: object, where: str) -> Sfx:
    if isinstance(value, str):
        return Sfx(_string(value, where))
    if not isinstance(value, dict):
        raise MangaPageError(f"{where}: expected a string or an object")
    unknown = sorted(set(value) - {"text", "style", "anchor", "position"})
    if unknown:
        raise MangaPageError(
            f"{where}.{unknown[0]}: unknown field, expected text, style, anchor or position"
        )
    text = _string(value.get("text"), f"{where}.text")
    _string(value.get("style", ""), f"{where}.style")  # checked, but not used yet
    position = _parse_position(value, f"{where}.position")
    # The contract allows any text here; only the name of a corner has a meaning.
    anchor_text = _string(value.get("anchor", ""), f"{where}.anchor")
    anchor = next((p for p in POSITIONS if p == anchor_text), None)
    if position is not None and anchor is not None and position != anchor:
        raise MangaPageError(f'{where}.position: "{position}" contradicts anchor "{anchor}"')
    return Sfx(text, position or anchor)


def _parse_sfx(value: object, where: str) -> tuple[Sfx, ...]:
    if value is None:
        return ()
    if isinstance(value, str):
        items = [_parse_sfx_item(value, where)]
    elif isinstance(value, list):
        items = [_parse_sfx_item(item, f"{where}[{i}]") for i, item in enumerate(value)]
    else:
        raise MangaPageError(f"{where}: expected a string, a list or null")
    return tuple(item for item in items if item.text)


def _parse_panel(value: object, images_dir: Path, where: str) -> PanelSpec:
    raw = _object(value, where)
    name = raw.get("image")
    if not isinstance(name, str) or not name:
        raise MangaPageError(f"{where}.image: expected a file name")
    image = images_dir / name
    if not image.is_file():
        raise MangaPageError(f"{where}.image: file not found: {image}")

    narration = [
        _parse_narration(item, f"{where}.narration[{i}]")
        for i, item in enumerate(_list(raw.get("narration", []), f"{where}.narration"))
    ]
    dialogue = [
        _parse_dialogue(item, f"{where}.dialogue[{i}]")
        for i, item in enumerate(_list(raw.get("dialogue", []), f"{where}.dialogue"))
    ]
    return PanelSpec(
        image,
        tuple(item for item in narration if item.text),
        tuple(line for line in dialogue if line.text),
        _parse_sfx(raw.get("sfx"), f"{where}.sfx"),
    )


def _parse_choice(
    page: dict[str, object], field: str, choices: tuple[_Choice, ...], default: _Choice, where: str
) -> _Choice:
    if field not in page:
        return default
    value = page[field]
    for choice in choices:
        if value == choice:
            return choice
    raise MangaPageError(f"{where}.{field}: expected one of {', '.join(choices)}, got {value!r}")


def _parse_page(value: object, images_dir: Path, defaults: PageSpec, where: str) -> PageSpec:
    raw = _object(value, where)
    direction = _parse_choice(
        raw, "reading_direction", READING_DIRECTIONS, defaults.reading_direction, where
    )
    layout = _parse_choice(raw, "layout", LAYOUTS, defaults.layout, where)
    style = _parse_choice(raw, "style", ART_STYLES, defaults.style, where)
    panels = _list(raw.get("panels"), f"{where}.panels")
    _check_panel_count(len(panels), f"{where}.panels", layout)
    return PageSpec(
        tuple(
            _parse_panel(panel, images_dir, f"{where}.panels[{i}]")
            for i, panel in enumerate(panels)
        ),
        direction,
        layout,
        style,
    )


def load_spec(
    path: Path,
    images_dir: Path | None = None,
    *,
    reading_direction: ReadingDirection = "ltr",
    layout: Layout = "grid",
    style: ArtStyle = "none",
) -> list[PageSpec]:
    """Read and validate the whole spec, including that every image exists.

    The keyword arguments apply to pages that do not set the field themselves.
    """
    try:
        data: object = json.loads(path.read_text(encoding="utf-8-sig"))
    except (OSError, ValueError) as e:
        raise MangaPageError(f"read spec {path}: {e}") from e

    raw_pages = _list(_object(data, "spec").get("pages"), "pages")
    if not raw_pages:
        raise MangaPageError("pages: at least one page is required")
    defaults = PageSpec((), reading_direction, layout, style)
    return [
        _parse_page(raw_page, images_dir or path.parent, defaults, f"pages[{i}]")
        for i, raw_page in enumerate(raw_pages)
    ]


def _check_panel_count(count: int, where: str, layout: Layout = "grid") -> None:
    most = MAX_WEBTOON_PANELS if layout == "webtoon" else max(GRIDS)
    if not 1 <= count <= most:
        raise MangaPageError(f"{where}: a {layout} page holds 1 to {most} panels, got {count}")


# --- Layout -----------------------------------------------------------------


def _split(start: int, end: int, parts: int, gap: int) -> list[tuple[int, int]]:
    """Split [start, end) into equal parts; the last one takes the remainder."""
    size = (end - start - gap * (parts - 1)) // parts
    spans = [(start + i * (size + gap), start + i * (size + gap) + size) for i in range(parts)]
    spans[-1] = (spans[-1][0], end)
    return spans


def layout_panels(
    count: int, style: PageStyle, reading_direction: ReadingDirection = "ltr"
) -> list[Rect]:
    """Panel boxes of the grid, borders included, in reading order."""
    _check_panel_count(count, "panels")
    grid = GRIDS[count]
    page = Rect(0, 0, style.width, style.height).inset(style.margin)
    step = -1 if reading_direction == "rtl" else 1
    return [
        Rect(left, top, right, bottom)
        for columns, (top, bottom) in zip(
            grid, _split(page.top, page.bottom, len(grid), style.gutter), strict=True
        )
        for left, right in _split(page.left, page.right, columns, style.gutter)[::step]
    ]


def layout_webtoon(
    sizes: Sequence[tuple[int, int]], style: PageStyle
) -> tuple[PageStyle, list[Rect]]:
    """Stack panels for images of the given sizes in a strip of the page's width.

    Returns the strip's own style and the panel boxes, borders included. All
    sizes derive from the width alone: the height is a result here, not an input.
    """
    _check_panel_count(len(sizes), "panels", "webtoon")
    style = PageStyle.for_page(style.width, style.width)
    left, right = style.margin, style.width - style.margin
    art_width = right - left - 2 * style.border
    boxes: list[Rect] = []
    top = style.margin
    for width, height in sizes:
        ratio = min(max(height / width, WEBTOON_MIN_RATIO), WEBTOON_MAX_RATIO)
        bottom = top + round(art_width * ratio) + 2 * style.border
        boxes.append(Rect(left, top, right, bottom))
        top = bottom + style.gutter
    return replace(style, height=boxes[-1].bottom + style.margin), boxes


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


def sfx_font_loader(path: Path | None = None) -> FontLoader:
    """Like font_loader, but prefers a bold system font. A given path is used as is."""
    if path is None:
        for name in BOLD_SYSTEM_FONTS:
            try:
                return font_loader(Path(ImageFont.truetype(name, 10).path))
            except OSError:
                continue
    return font_loader(path)


def _is_bold(font: Font) -> bool:
    if not isinstance(font, ImageFont.FreeTypeFont):
        return False
    style = (font.getname()[1] or "").lower()
    return any(word in style for word in ("bold", "black", "heavy"))


def _sfx_strokes(font: Font, size: int) -> tuple[int, int]:
    """Widths around the letters: white that fakes a bold font, all with the outline."""
    thicken = 0 if _is_bold(font) else max(1, round(size / 24))
    return thicken, thicken + max(2, round(size / 8))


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


# --- Placement --------------------------------------------------------------


class _SumTable:
    """Summed-area table: the sum over any box in constant time."""

    def __init__(self, values: Sequence[int], width: int) -> None:
        above = [0] * (width + 1)
        self._rows = [above]
        for start in range(0, len(values), width):
            row = accumulate(values[start : start + width], initial=0)
            above = [a + b for a, b in zip(above, row, strict=True)]
            self._rows.append(above)

    def total(self, r: Rect) -> int:
        top, bottom = self._rows[r.top], self._rows[r.bottom]
        return bottom[r.right] - bottom[r.left] - top[r.right] + top[r.left]


class PanelArt:
    """Tells how much art a box on the panel would hide.

    Works on a small blurred grey copy, so it is fast and screentone dots turn
    into flat greys. Edges and contrast are compared with the panel's own
    average, which makes busy and calm, grey and colour panels comparable. It
    does not detect faces: it only assumes that a head is likely in the upper
    middle, unless that zone is flat.
    """

    def __init__(self, image: Image.Image) -> None:
        self._source = image.size
        width = min(ANALYSIS_WIDTH, image.width)
        height = max(3, round(image.height * width / image.width))
        grey = image.convert("L").resize((width, height), Image.Resampling.BOX)
        grey = grey.filter(ImageFilter.BoxBlur(1))
        # The filter leaves border pixels as they were: they are not edges.
        inner = (1, 1, width - 1, height - 1)
        edges = Image.new("L", grey.size, 0)
        edges.paste(grey.filter(ImageFilter.FIND_EDGES).crop(inner), inner)

        luminance = grey.tobytes()
        self._size = (width, height)
        self._edges = _SumTable(edges.tobytes(), width)
        self._ink = _SumTable([int(v < INK_LUMINANCE) for v in luminance], width)
        self._light = _SumTable(luminance, width)
        self._light_squared = _SumTable([v * v for v in luminance], width)

        whole = Rect(0, 0, width, height)
        self._panel_edges = self._mean(self._edges, whole)
        self._panel_contrast = self._contrast(whole)
        self._head = Rect(
            round(image.width * HEAD_ZONE_X[0]),
            round(image.height * HEAD_ZONE_Y[0]),
            round(image.width * HEAD_ZONE_X[1]),
            round(image.height * HEAD_ZONE_Y[1]),
        )
        self._has_head = self._contrast(self._scaled(self._head)) > DETAIL_FLOOR

    @staticmethod
    def _mean(table: _SumTable, r: Rect) -> float:
        return table.total(r) / (r.width * r.height)

    def _contrast(self, r: Rect) -> float:
        """Standard deviation of luminance."""
        area = r.width * r.height
        # Integers until the end: a flat box gives exactly 0.
        spread = area * self._light_squared.total(r) - self._light.total(r) ** 2
        return math.sqrt(spread) / area

    def _scaled(self, r: Rect) -> Rect:
        """The box on the small copy, at least one pixel in size."""
        (width, height), (source_width, source_height) = self._size, self._source
        left = min(r.left * width // source_width, width - 1)
        top = min(r.top * height // source_height, height - 1)
        right = min(math.ceil(r.right * width / source_width), width)
        bottom = min(math.ceil(r.bottom * height / source_height), height)
        return Rect(left, top, max(right, left + 1), max(bottom, top + 1))

    def cost(self, r: Rect) -> float:
        """Cost of covering a box given in pixels of the panel image."""
        small = self._scaled(r)
        edges = self._mean(self._edges, small)
        contrast = self._contrast(small)
        cost = (
            WEIGHT_EDGES * edges / (edges + self._panel_edges + EDGE_FLOOR)
            + WEIGHT_INK * self._mean(self._ink, small)
            + WEIGHT_DETAIL * contrast / (contrast + self._panel_contrast + DETAIL_FLOOR)
        )
        if self._has_head:
            head = self._head
            across = min(r.right, head.right) - max(r.left, head.left)
            down = min(r.bottom, head.bottom) - max(r.top, head.top)
            smaller = min(r.width * r.height, head.width * head.height)
            cost += WEIGHT_HEAD * max(0, across) * max(0, down) / smaller
        return cost


@dataclass(frozen=True)
class _Item:
    """Measured text that has no place yet."""

    lines: tuple[str, ...]
    is_bubble: bool
    width: int
    height: int  # tail included
    tail_height: int
    corners: tuple[Position, ...]  # allowed ones, the preferred first
    pinned: bool  # the spec names the corner


def _measure_items(
    panel: PanelSpec,
    area: Rect,
    load: FontLoader,
    size: int,
    reading_direction: ReadingDirection,
) -> list[_Item]:
    """Wrap the panel's text and list the corners allowed for each item.

    Captions prefer the side where reading starts. Bubbles prefer to alternate
    sides, starting opposite the captions. Every bubble counts as one step of
    the alternation, even with an explicit side.
    """
    near, far = POSITIONS, RIGHT_FIRST
    if reading_direction == "rtl":
        near, far = far, near
    font = load(size)
    line_height = _line_height(font)
    pad_x, pad_y = _padding(size)

    def measure(text: str, is_bubble: bool, corners: tuple[Position, ...], pinned: bool) -> _Item:
        share = BUBBLE_WIDTH if is_bubble else CAPTION_WIDTH
        lines = wrap_text(text, font, int(area.width * share) - 2 * pad_x)
        text_width = math.ceil(max(font.getlength(line) for line in lines))
        # A one-letter bubble still needs a straight edge for the tail.
        width = max(text_width + 2 * pad_x, 3 * size if is_bubble else 0)
        tail = round(size * 0.7) if is_bubble else 0
        height = len(lines) * line_height + 2 * pad_y + tail
        return _Item(tuple(lines), is_bubble, width, height, tail, corners, pinned)

    items: list[_Item] = []
    for entry in panel.narration:
        caption = Narration(entry) if isinstance(entry, str) else entry
        pin = caption.position
        items.append(measure(caption.text, False, (pin,) if pin else near, pin is not None))
    prefer_far = bool(panel.narration)
    for line in panel.dialogue:
        corners = far if prefer_far else near
        if line.position is not None:
            corners = (line.position,)
        elif line.side is not None:
            corners = tuple(p for p in POSITIONS if _side_of(p) == line.side)
        items.append(measure(line.text, True, corners, line.position is not None))
        prefer_far = not prefer_far
    return items


# The corner of each item; None: not decided yet, the item is left out.
_Corners = tuple[Position | None, ...]


def _arrange(
    items: list[_Item], corners: _Corners, area: Rect, gap: int, limit: float
) -> dict[int, Rect] | None:
    """Stack items from their corners, or return None if they are higher than limit.

    Items stay in list order from top to bottom, so the last one is the lowest
    in a bottom corner. Pinned items are the closest to the edge. The others
    take one level each, whatever the side, and may stand beside pinned ones.
    """
    rects: dict[int, Rect] = {}
    used: list[int] = []
    for half in ("top", "bottom"):
        order = [i for i, corner in enumerate(corners) if corner and corner.startswith(half)]
        if half == "bottom":
            order.reverse()
        order.sort(key=lambda i: not items[i].pinned)
        # Distances from the panel's edge: horizontal span and far end of each item.
        placed: list[tuple[int, int, int]] = []
        level = 0
        for i in order:
            item, corner = items[i], corners[i]
            on_right = corner is not None and _side_of(corner) == "right"
            left = area.right - item.width if on_right else area.left
            right = left + item.width
            near = 0 if item.pinned else level
            for other_left, other_right, end in placed:
                if left < other_right + gap and other_left < right + gap:
                    near = max(near, end + gap)
            far = near + item.height
            placed.append((left, right, far))
            if not item.pinned:
                level = far + gap
            top = area.top + near if half == "top" else area.bottom - far
            rects[i] = Rect(left, top, right, top + item.height)
        if placed:
            used.append(max(end for _, _, end in placed))
    return rects if sum(used) + gap * (len(used) - 1) <= limit else None


def _placement_cost(
    items: list[_Item], corners: _Corners, rects: dict[int, Rect], art: PanelArt | None, inner: Rect
) -> float:
    cost = 0.0
    bottom_items = 0
    for i, rect in sorted(rects.items()):
        corner = corners[i]
        if items[i].pinned or corner is None:
            continue
        cost += WEIGHT_PREFERENCE * items[i].corners.index(corner)
        if corner.startswith("bottom"):
            bottom_items += 1
        else:
            cost += WEIGHT_ORDER * bottom_items  # they come earlier but are read later
        if art is not None:
            cost += art.cost(rect.moved(-inner.left, -inner.top))
    return round(cost, 9)


def _choose_corners(
    items: list[_Item], area: Rect, gap: int, limit: float, art: PanelArt | None, inner: Rect
) -> tuple[_Corners, dict[int, Rect]] | None:
    """Find a cheap placement with a beam search, or None if the text does not fit.

    Without pinned items the total height does not depend on the corners, so
    text that fits in one stack always has a placement.
    """
    start: _Corners = tuple(item.corners[0] if item.pinned else None for item in items)
    rects = _arrange(items, start, area, gap, limit)
    if rects is None:
        return None
    beam = [(0.0, start, rects)]
    for i, item in enumerate(items):
        if item.pinned:
            continue
        options: list[tuple[float, _Corners, dict[int, Rect]]] = []
        for _, before, _ in beam:
            for corner in item.corners:
                corners = (*before[:i], corner, *before[i + 1 :])
                rects = _arrange(items, corners, area, gap, limit)
                if rects is not None:
                    cost = _placement_cost(items, corners, rects, art, inner)
                    options.append((cost, corners, rects))
        if not options:
            return None
        # The sort is stable: equal options stay in the order of preference.
        beam = sorted(options, key=lambda option: option[0])[:BEAM_WIDTH]
    _, corners, rects = beam[0]
    return corners, rects


def place_overlays(
    panel: PanelSpec,
    box: Rect,
    style: PageStyle,
    load: FontLoader,
    image: Image.Image | None = None,
    reading_direction: ReadingDirection = "ltr",
) -> list[Overlay]:
    """Place the panel's text inside its border with the largest font that fits.

    image is the panel's art as it is pasted inside the border. Without it the
    panel is treated as blank, and only the preferred order of corners matters.
    The result keeps the order of the spec: narration, then dialogue.
    """
    if not panel.narration and not panel.dialogue:
        return []
    inner = box.inset(style.border)
    area = box.inset(style.border + style.gutter // 2)
    art = None if image is None else PanelArt(image)
    # Wrapping long text is slow and does not depend on the height budget.
    measured = cache(lambda size: _measure_items(panel, area, load, size, reading_direction))
    for budget in TEXT_HEIGHT_BUDGETS:
        for size in range(style.font_max, style.font_min - 1, -1):
            items = measured(size)
            gap = max(2, size // 3)
            chosen = _choose_corners(items, area, gap, area.height * budget, art, inner)
            if chosen is None:
                continue
            corners, rects = chosen
            overlays: list[Overlay] = []
            for i, item in enumerate(items):
                corner = corners[i]
                assert corner is not None  # the search decides on every item
                towards_middle = 1 if _side_of(corner) == "left" else -1
                shift = round(size * 0.5) * towards_middle if item.is_bubble else 0
                overlays.append(
                    Overlay(
                        rects[i],
                        item.lines,
                        size,
                        item.is_bubble,
                        corner,
                        item.tail_height,
                        shift,
                    )
                )
            return overlays
    raise MangaPageError(
        f"too much text for the panel with {panel.image.name}: it does not fit "
        f"even at {style.font_min} px; shorten it or move some to another panel"
    )


def _sfx_bbox(text: str, font: Font, size: int) -> tuple[int, int, int, int]:
    """Box of the drawn text, outline included, relative to the drawing origin."""
    _, stroke = _sfx_strokes(font, size)
    left, top, right, bottom = font.getbbox(text, stroke_width=stroke)
    return math.floor(left), math.floor(top), math.ceil(right), math.ceil(bottom)


def _corner_rect(corner: Position, width: int, height: int, area: Rect) -> Rect:
    left = area.left if _side_of(corner) == "left" else area.right - width
    top = area.top if corner.startswith("top") else area.bottom - height
    return Rect(left, top, left + width, top + height)


def _free_spots(
    width: int, height: int, area: Rect, occupied: Sequence[Rect], gap: int, rtl: bool
) -> list[Rect]:
    """Places for a box inside area, at least gap away from the occupied ones.

    Corners come first, then a coarse grid with the middles of the edges. The
    grid also has lines right beside the occupied boxes, so that if the box fits
    anywhere at all, at least one place is found.
    """
    last_left, last_top = area.right - width, area.bottom - height
    if last_left < area.left or last_top < area.top:
        return []
    steps = range(SFX_GRID_STEPS + 1)
    lefts = [area.left + (last_left - area.left) * i // SFX_GRID_STEPS for i in steps]
    tops = [area.top + (last_top - area.top) * i // SFX_GRID_STEPS for i in steps]
    if rtl:
        lefts.reverse()
    for r in occupied:
        lefts += [x for x in (r.left - gap - width, r.right + gap) if area.left <= x <= last_left]
        tops += [y for y in (r.top - gap - height, r.bottom + gap) if area.top <= y <= last_top]

    corners = RIGHT_FIRST if rtl else POSITIONS
    spots = [_corner_rect(corner, width, height, area) for corner in corners]
    spots += [Rect(x, y, x + width, y + height) for y in tops for x in lefts]
    return [
        spot
        for spot in dict.fromkeys(spots)
        if not any(
            spot.left < r.right + gap
            and r.left < spot.right + gap
            and spot.top < r.bottom + gap
            and r.top < spot.bottom + gap
            for r in occupied
        )
    ]


def place_sfx(
    panel: PanelSpec,
    box: Rect,
    style: PageStyle,
    load: FontLoader,
    overlays: Sequence[Overlay] = (),
    image: Image.Image | None = None,
    reading_direction: ReadingDirection = "ltr",
) -> list[SfxOverlay]:
    """Place the panel's sound effects, one line each, around its captions and bubbles.

    A pinned item goes to its corner or, if that is taken, to the free place
    nearest to it. The others then go where they hide the least art; on a blank
    panel, to the first free corner. All items of a panel share the largest font
    size at which each of them finds a place. The result keeps the spec's order.
    """
    if not panel.sfx:
        return []
    inner = box.inset(style.border)
    area = box.inset(style.border + style.gutter // 2)
    gap = max(2, style.gutter // 2)
    art = None if image is None else PanelArt(image)
    entries = [Sfx(entry) if isinstance(entry, str) else entry for entry in panel.sfx]
    texts = [" ".join(entry.text.split()) for entry in entries]
    # Pinned items choose first; the sort is stable.
    order = sorted(range(len(entries)), key=lambda i: entries[i].position is None)

    def hidden_art(spot: Rect) -> float:
        return 0.0 if art is None else round(art.cost(spot.moved(-inner.left, -inner.top)), 9)

    def place_all(size: int) -> dict[int, Rect] | None:
        font = load(size)
        occupied = [overlay.rect for overlay in overlays]
        rects: dict[int, Rect] = {}
        for i in order:
            left, top, right, bottom = _sfx_bbox(texts[i], font, size)
            width, height = max(1, right - left), max(1, bottom - top)
            spots = _free_spots(width, height, area, occupied, gap, reading_direction == "rtl")
            if not spots:
                return None
            pin = entries[i].position
            if pin is None:
                rects[i] = min(spots, key=hidden_art)
            else:
                goal = _corner_rect(pin, width, height, area)
                rects[i] = min(
                    spots, key=lambda s: math.hypot(s.left - goal.left, s.top - goal.top)
                )
            occupied.append(rects[i])
        return rects

    for size in range(round(style.font_max * SFX_FONT_SCALE), style.font_min - 1, -1):
        rects = place_all(size)
        if rects is not None:
            return [SfxOverlay(rects[i], text, size) for i, text in enumerate(texts)]
    raise MangaPageError(
        f"no room for sfx in the panel with {panel.image.name}: it does not fit beside "
        f"the other text even at {style.font_min} px; shorten or remove some text"
    )


# --- Drawing ----------------------------------------------------------------


def _open_image(path: Path) -> Image.Image:
    """Load an image the right way up."""
    try:
        with Image.open(path) as source:
            return ImageOps.exif_transpose(source).convert("RGBA")
    except (OSError, Image.DecompressionBombError) as e:
        raise MangaPageError(f"read image {path}: {e}") from e


def _load_image(path: Path, size: tuple[int, int]) -> Image.Image:
    """Load an image and scale it to cover size, cropping around the center."""
    rgba = _open_image(path)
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
        # The tip is a line join, keep its thickness inside rect.
        if overlay.tail_up:
            base, tip_y = body.top + outline - 1, overlay.rect.top + outline
        else:
            base, tip_y = body.bottom - outline, overlay.rect.bottom - 1 - outline
        left, right = (middle - half, base), (middle + half, base)
        tip = (middle + overlay.tail_shift, tip_y)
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


def _draw_sfx(draw: ImageDraw.ImageDraw, sfx: SfxOverlay, load: FontLoader) -> None:
    """White letters with a thick black outline: readable on any art."""
    font = load(sfx.font_size)
    thicken, stroke = _sfx_strokes(font, sfx.font_size)
    left, top, _, _ = _sfx_bbox(sfx.text, font, sfx.font_size)
    origin = (sfx.rect.left - left, sfx.rect.top - top)
    for color, width in ((BLACK, stroke), (WHITE, thicken)):
        draw.text(origin, sfx.text, font=font, fill=color, stroke_width=width, stroke_fill=color)


def render_page(
    page: PageSpec, style: PageStyle, load: FontLoader, load_sfx: FontLoader | None = None
) -> Image.Image:
    """Draw one page. A webtoon page takes only the width from style.

    load_sfx gives the font of sound effects, see sfx_font_loader; the default
    is load, thickened if it is not bold.
    """
    load_sfx = load_sfx or load
    if page.layout == "webtoon":
        # Images are read again below: keeping them all in memory costs more.
        sizes = [_open_image(panel.image).size for panel in page.panels]
        style, boxes = layout_webtoon(sizes, style)
    else:
        boxes = layout_panels(len(page.panels), style, page.reading_direction)
    canvas = Image.new("RGB", (style.width, style.height), WHITE)
    draw = ImageDraw.Draw(canvas)
    for panel, box in zip(page.panels, boxes, strict=True):
        inner = box.inset(style.border)
        image = _load_image(panel.image, (inner.width, inner.height))
        if page.style != "none":
            image = apply_screentone(image, page.style)
        overlays = place_overlays(panel, box, style, load, image, page.reading_direction)
        effects = place_sfx(panel, box, style, load_sfx, overlays, image, page.reading_direction)
        draw.rectangle((box.left, box.top, box.right - 1, box.bottom - 1), fill=BLACK)
        canvas.paste(image, (inner.left, inner.top))
        for overlay in overlays:
            _draw_overlay(draw, overlay, load, style.outline)
        for effect in effects:
            _draw_sfx(draw, effect, load_sfx)
    return canvas


def render_pages(
    pages: list[PageSpec],
    out_dir: Path,
    style: PageStyle,
    load: FontLoader,
    load_sfx: FontLoader | None = None,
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
            render_page(page, style, load, load_sfx).save(target)
    except OSError as e:
        raise MangaPageError(f"write pages to {out_dir}: {e}") from e
    return targets


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--spec", type=Path, required=True, help="JSON file describing the pages")
    parser.add_argument("--out", type=Path, required=True, help="folder for page-NN.png")
    parser.add_argument("--width", type=int, default=DEFAULT_WIDTH)
    parser.add_argument(
        "--height", type=int, default=DEFAULT_HEIGHT, help="not used by webtoon pages"
    )
    parser.add_argument("--images-dir", type=Path, help="default: the folder of --spec")
    parser.add_argument(
        "--font", type=Path, help="TrueType/OpenType file; default: a system font with Cyrillic"
    )
    parser.add_argument(
        "--reading-direction",
        choices=READING_DIRECTIONS,
        default="ltr",
        help="for pages without reading_direction (default: %(default)s)",
    )
    parser.add_argument(
        "--layout",
        choices=LAYOUTS,
        default="grid",
        help="for pages without layout (default: %(default)s)",
    )
    parser.add_argument(
        "--style",
        choices=ART_STYLES,
        default="none",
        help="art filter for pages without style (default: %(default)s)",
    )
    args = parser.parse_args(argv)
    try:
        pages = load_spec(
            args.spec,
            args.images_dir,
            reading_direction=args.reading_direction,
            layout=args.layout,
            style=args.style,
        )
        has_grid = any(page.layout == "grid" for page in pages)
        style = PageStyle.for_page(args.width, args.height if has_grid else args.width)
        has_sfx = any(panel.sfx for page in pages for panel in page.panels)
        load_sfx = sfx_font_loader(args.font) if has_sfx else None
        written = render_pages(pages, args.out, style, font_loader(args.font), load_sfx)
    except MangaPageError as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    for path in written:
        print(path)
    return 0


if __name__ == "__main__":
    sys.exit(main())

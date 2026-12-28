import json
from collections.abc import Sequence
from dataclasses import replace
from itertools import combinations, pairwise, product
from pathlib import Path

import pytest
from PIL import Image, ImageChops, ImageColor, ImageDraw, ImageFont, ImageOps

from rm2v_ml import manga_page, screentone
from rm2v_ml.contracts import CONTRACTS_DIR
from rm2v_ml.manga_page import (
    ART_STYLES,
    LAYOUTS,
    POSITIONS,
    ArtStyle,
    Dialogue,
    Layout,
    MangaPageError,
    Narration,
    PageSpec,
    PageStyle,
    PanelSpec,
    Position,
    ReadingDirection,
    Rect,
    Sfx,
    SfxOverlay,
    Side,
    font_loader,
    layout_panels,
    layout_webtoon,
    load_spec,
    main,
    place_overlays,
    place_sfx,
    render_page,
    sfx_font_loader,
    wrap_text,
)

STYLE = PageStyle.for_page(1240, 1754)
RUSSIAN = "Съешь ещё этих мягких французских булок, да выпей же чаю."


def overlap(a: Rect, b: Rect) -> bool:
    return a.left < b.right and b.left < a.right and a.top < b.bottom and b.top < a.bottom


def contains(outer: Rect, inner: Rect) -> bool:
    return (
        outer.left <= inner.left < inner.right <= outer.right
        and outer.top <= inner.top < inner.bottom <= outer.bottom
    )


def is_black(page: Image.Image, x: int, y: int) -> bool:
    return page.getpixel((x, y)) == (0, 0, 0)


def make_image(path: Path, size: tuple[int, int] = (40, 30), color: str = "red") -> Path:
    Image.new("RGB", size, color).save(path)
    return path


def write_spec(folder: Path, panels: list[dict[str, object]], **page: object) -> Path:
    path = folder / "pages.json"
    spec = {"pages": [{"panels": panels, **page}]}
    path.write_text(json.dumps(spec, ensure_ascii=False), encoding="utf-8")
    return path


@pytest.mark.parametrize("count", [1, 2, 3, 4])
@pytest.mark.parametrize("size", [(1240, 1754), (333, 501), (1000, 400)])
def test_layout_stays_in_margins_without_overlap(count: int, size: tuple[int, int]) -> None:
    style = PageStyle.for_page(*size)
    boxes = layout_panels(count, style)
    assert len(boxes) == count
    page = Rect(0, 0, *size).inset(style.margin)
    assert all(contains(page, box) for box in boxes)
    # Growing one box by almost a gutter proves the gutter is there.
    for a, b in combinations(boxes, 2):
        assert not overlap(a.inset(1 - style.gutter), b)
    assert boxes[0].left == page.left and boxes[0].top == page.top
    assert boxes[-1].right == page.right and boxes[-1].bottom == page.bottom


def test_layout_reads_rows_left_to_right() -> None:
    wide, left, right = layout_panels(3, STYLE)
    assert wide.width > left.width + right.width
    assert left.top == right.top > wide.bottom
    assert left.right < right.left


@pytest.mark.parametrize("width", [40, 90, 250, 2000])
@pytest.mark.parametrize(
    "text", [RUSSIAN, "Plain Latin text", "Превысокомногорассмотрительствующий"]
)
def test_wrap_respects_width_and_keeps_text(text: str, width: int) -> None:
    font = font_loader()(24)
    lines = wrap_text(text, font, width)
    assert all(font.getlength(line) <= width for line in lines)
    assert "".join(lines).replace(" ", "") == text.replace(" ", "")


def test_wrap_keeps_line_breaks() -> None:
    assert wrap_text("раз два\nтри", font_loader()(20), 1000) == ["раз два", "три"]


def test_wrap_rejects_width_narrower_than_a_letter() -> None:
    with pytest.raises(MangaPageError, match="cannot hold"):
        wrap_text("Ж", font_loader()(24), 1)


@pytest.mark.parametrize("count", [1, 2, 3, 4])
def test_overlays_stay_inside_panel_without_overlap(count: int) -> None:
    lines = (Dialogue("А?"), Dialogue(RUSSIAN), Dialogue("Нет!"), Dialogue(RUSSIAN * 2))
    panel = PanelSpec(Path("p.png"), (RUSSIAN, "Ночь."), lines)
    for box in layout_panels(count, STYLE):
        overlays = place_overlays(panel, box, STYLE, font_loader())
        assert [o.is_bubble for o in overlays] == [False] * 2 + [True] * 4
        assert all(contains(box.inset(STYLE.border), o.rect) for o in overlays)
        assert not any(overlap(a.rect, b.rect) for a, b in combinations(overlays, 2))
        # Bubbles alternate sides, starting opposite the captions.
        on_right = [o.rect.left - box.left > box.right - o.rect.right for o in overlays[2:]]
        assert on_right == [True, False, True, False]


@pytest.mark.parametrize("narration", [(), ("Ночь.",)])
@pytest.mark.parametrize("side", ["left", "right"])
def test_side_places_bubble_and_leans_tail_to_the_middle(
    tmp_path: Path, side: Side, narration: tuple[str, ...]
) -> None:
    lines = (Dialogue("Кто здесь?", side=side), Dialogue("Я.", side=side))
    panel = PanelSpec(make_image(tmp_path / "p.png"), narration, lines)
    box = layout_panels(1, STYLE)[0]
    page = render_page(PageSpec((panel,)), STYLE, font_loader())
    area = box.inset(STYLE.border + STYLE.gutter // 2)
    for bubble in place_overlays(panel, box, STYLE, font_loader())[len(narration) :]:
        rect = bubble.rect
        if side == "left":
            assert rect.left == area.left and bubble.tail_shift > 0
        else:
            assert rect.right == area.right and bubble.tail_shift < 0
        # The lowest black pixels are the tip: it is drawn on the same side.
        tail = range(rect.bottom - 1, bubble.body.bottom - 1, -1)
        rows = ([x for x in range(rect.left, rect.right) if is_black(page, x, y)] for y in tail)
        tip = next(row for row in rows if row)
        middle = (rect.left + rect.right) / 2
        assert all((x > middle) == (side == "left") for x in tip)


def test_explicit_side_does_not_move_other_bubbles() -> None:
    box = layout_panels(1, STYLE)[0]
    texts = ("Раз.", "Два.", "Три.", "Четыре.")
    auto = PanelSpec(Path("p"), (), tuple(Dialogue(t) for t in texts))
    # The second bubble is on the right by default.
    mixed = PanelSpec(
        Path("p"), (), tuple(Dialogue(t, side="left" if t == "Два." else None) for t in texts)
    )
    before = place_overlays(auto, box, STYLE, font_loader())
    after = place_overlays(mixed, box, STYLE, font_loader())
    assert [a == b for a, b in zip(before, after, strict=True)] == [True, False, True, True]


def test_side_is_read_from_the_spec(tmp_path: Path) -> None:
    make_image(tmp_path / "p.png")
    dialogue = [{"text": "А", "side": "left"}, {"text": "Б", "side": "right"}, {"text": "В"}]
    pages = load_spec(write_spec(tmp_path, [{"image": "p.png", "dialogue": dialogue}]))
    assert [line.side for line in pages[0].panels[0].dialogue] == ["left", "right", None]


@pytest.mark.parametrize("side", ["center", "Left", "", None, 1, True, ["left"], {}])
def test_bad_side_is_rejected(tmp_path: Path, side: object) -> None:
    make_image(tmp_path / "p.png")
    panels: list[dict[str, object]] = [
        {"image": "p.png"},
        {"image": "p.png", "dialogue": [{"text": "А", "side": side}]},
    ]
    where = r"pages\[0\]\.panels\[1\]\.dialogue\[0\]\.side: "
    with pytest.raises(MangaPageError, match=where):
        load_spec(write_spec(tmp_path, panels))


def test_narration_is_a_string_or_an_object(tmp_path: Path) -> None:
    make_image(tmp_path / "p.png")
    narration = ["Ночь.", {"text": " Дождь. "}, {"text": "Утро.", "position": "bottom-right"}]
    # Empty text is dropped in both forms.
    panel: dict[str, object] = {"image": "p.png", "narration": [*narration, "", {"text": " "}]}
    pages = load_spec(write_spec(tmp_path, [panel]))
    assert pages[0].panels[0].narration == (
        Narration("Ночь."),
        Narration("Дождь."),
        Narration("Утро.", "bottom-right"),
    )


@pytest.mark.parametrize("position", POSITIONS)
def test_dialogue_position_may_repeat_the_side(tmp_path: Path, position: Position) -> None:
    make_image(tmp_path / "p.png")
    side = position.split("-")[1]
    dialogue = [{"text": "А", "position": position}, {"text": "Б", "position": position}]
    dialogue[1]["side"] = side
    pages = load_spec(write_spec(tmp_path, [{"image": "p.png", "dialogue": dialogue}]))
    first, second = pages[0].panels[0].dialogue
    assert (first.position, first.side) == (position, None)
    assert (second.position, second.side) == (position, side)


@pytest.mark.parametrize("position", POSITIONS)
def test_side_contradicting_position_is_rejected(tmp_path: Path, position: Position) -> None:
    make_image(tmp_path / "p.png")
    side = "right" if position.endswith("left") else "left"
    dialogue = [{"text": "А", "side": side, "position": position}]
    with pytest.raises(MangaPageError, match=r"dialogue\[0\]\.position: .*contradicts side"):
        load_spec(write_spec(tmp_path, [{"image": "p.png", "dialogue": dialogue}]))


@pytest.mark.parametrize("field", ["narration", "dialogue"])
@pytest.mark.parametrize("position", ["center", "left", "Top-Left", "", None, 1, True, [], {}])
def test_bad_position_is_rejected(tmp_path: Path, field: str, position: object) -> None:
    make_image(tmp_path / "p.png")
    panel: dict[str, object] = {
        "image": "p.png",
        field: [{"text": "А"}, {"text": "Б", "position": position}],
    }
    where = rf"pages\[0\]\.panels\[0\]\.{field}\[1\]\.position: "
    with pytest.raises(MangaPageError, match=where):
        load_spec(write_spec(tmp_path, [panel]))


@pytest.mark.parametrize(
    ("item", "message"),
    [
        (1, r"narration\[0\]: expected a string or an object"),
        (None, r"narration\[0\]: expected a string or an object"),
        (["А"], r"narration\[0\]: expected a string or an object"),
        ({}, r"narration\[0\]\.text: expected a string"),
        ({"text": 5}, r"narration\[0\]\.text: expected a string"),
        ({"text": "А", "positon": "top-left"}, r"narration\[0\]\.positon: unknown field"),
    ],
)
def test_bad_narration_item_is_rejected(tmp_path: Path, item: object, message: str) -> None:
    make_image(tmp_path / "p.png")
    with pytest.raises(MangaPageError, match=message):
        load_spec(write_spec(tmp_path, [{"image": "p.png", "narration": [item]}]))


def panel_art(box: Rect, busy: tuple[Position, ...] = (), head: bool = False) -> Image.Image:
    """A light panel with hatched corners and, optionally, a drawn head."""
    inner = box.inset(STYLE.border)
    width, height = inner.width, inner.height
    image = Image.new("RGB", (width, height), (230, 235, 240))
    draw = ImageDraw.Draw(image)
    for corner in busy:
        left = 0 if corner.endswith("left") else width // 2
        top = 0 if corner.startswith("top") else height // 2
        for x in range(left, left + width // 2, 48):
            draw.rectangle((x, top, x + 23, top + height // 2), fill=(20, 30, 60))
    if head:
        zone = (width * 0.3, height * 0.08, width * 0.7, height * 0.45)
        draw.ellipse(zone, fill=(240, 205, 180), outline=(20, 20, 20), width=6)
    return image


def as_screentone(image: Image.Image) -> Image.Image:
    return screentone.apply_screentone(image)


def place(
    panel: PanelSpec, count: int = 1, art: Image.Image | None = None
) -> list[manga_page.Overlay]:
    return place_overlays(panel, layout_panels(count, STYLE)[0], STYLE, font_loader(), art)


def narrate(*items: Narration | str) -> PanelSpec:
    return PanelSpec(Path("p.png"), items)


@pytest.mark.parametrize("toned", [False, True])
@pytest.mark.parametrize("clean", POSITIONS)
def test_narration_goes_to_the_only_clean_corner(clean: Position, toned: bool) -> None:
    art = panel_art(layout_panels(1, STYLE)[0], tuple(p for p in POSITIONS if p != clean))
    if toned:
        art = as_screentone(art)
    assert [o.position for o in place(narrate("Ночь."), art=art)] == [clean]


@pytest.mark.parametrize("toned", [False, True])
@pytest.mark.parametrize("count", [1, 2, 4])
def test_auto_text_keeps_off_the_head(count: int, toned: bool) -> None:
    box = layout_panels(count, STYLE)[0]
    art = panel_art(box, head=True)
    if toned:
        art = as_screentone(art)
    inner = box.inset(STYLE.border)
    head = Rect(
        inner.left + round(inner.width * 0.3),
        inner.top + round(inner.height * 0.08),
        inner.left + round(inner.width * 0.7),
        inner.top + round(inner.height * 0.45),
    )
    panel = PanelSpec(Path("p.png"), (RUSSIAN * 3,), (Dialogue("Кто здесь?"),))
    # The old placement, still used for blank panels, covers the head.
    assert any(overlap(o.rect, head) for o in place(panel, count))
    assert not any(overlap(o.rect, head) for o in place(panel, count, art))


@pytest.mark.parametrize("color", ["white", "black", "red", (128, 128, 128)])
def test_uniform_panel_uses_the_default_order(color: str | tuple[int, int, int]) -> None:
    inner = layout_panels(1, STYLE)[0].inset(STYLE.border)
    art = Image.new("RGB", (inner.width, inner.height), color)
    panel = PanelSpec(Path("p.png"), ("Ночь.",), (Dialogue("Кто здесь?"), Dialogue("Я.")))
    overlays = place(panel, art=art)
    assert [o.position for o in overlays] == ["top-left", "top-right", "top-left"]
    assert overlays == place(panel)


def test_placement_is_repeatable() -> None:
    art = panel_art(layout_panels(1, STYLE)[0], ("top-left", "bottom-right"), head=True)
    lines = (Dialogue("Кто здесь?"), Dialogue(RUSSIAN, side="left"), Dialogue("Я."))
    panel = PanelSpec(Path("p.png"), (RUSSIAN, "Ночь."), lines)
    first = place(panel, art=art)
    assert all(place(panel, art=art.copy()) == first for _ in range(3))


@pytest.mark.parametrize("position", POSITIONS)
def test_explicit_position_is_honoured_in_a_busy_corner(position: Position) -> None:
    box = layout_panels(1, STYLE)[0]
    area = box.inset(STYLE.border + STYLE.gutter // 2)
    art = panel_art(box, (position,), head=True)
    caption = narrate(Narration(RUSSIAN, position))
    bubble = PanelSpec(Path("p.png"), (), (Dialogue("Кто здесь?", position=position),))
    for panel in (caption, bubble):
        (overlay,) = place(panel, art=art)
        rect = overlay.rect
        assert overlay.position == position
        if position.startswith("top"):
            assert rect.top == area.top
        else:
            assert rect.bottom == area.bottom
        if position.endswith("left"):
            assert rect.left == area.left and overlay.tail_shift >= 0
        else:
            assert rect.right == area.right and overlay.tail_shift <= 0


@pytest.mark.parametrize("position", POSITIONS)
def test_items_sharing_a_corner_read_from_top_to_bottom(position: Position) -> None:
    items = tuple(Narration(text, position) for text in ("Раз.", RUSSIAN, "Три."))
    panel = PanelSpec(Path("p.png"), items, (Dialogue("Кто здесь?", position=position),))
    overlays = place(panel, 4)
    assert {o.position for o in overlays} == {position}
    assert all(a.rect.bottom < b.rect.top for a, b in pairwise(overlays))


@pytest.mark.parametrize(("side", "other"), [("left", "right"), ("right", "left")])
def test_side_only_chooses_top_or_bottom(side: Side, other: Side) -> None:
    box = layout_panels(1, STYLE)[0]
    panel = PanelSpec(Path("p.png"), (), (Dialogue("Кто здесь?", side=side),))
    busy: dict[Side, tuple[Position, Position]] = {
        "left": ("top-left", "bottom-left"),
        "right": ("top-right", "bottom-right"),
    }
    top, bottom = busy[side]
    assert place(panel)[0].position == top
    assert place(panel, art=panel_art(box, (top,)))[0].position == bottom
    # A cleaner corner on the other side does not matter.
    assert place(panel, art=panel_art(box, (top, bottom)))[0].position in (top, bottom)
    assert place(panel, art=panel_art(box, busy[other]))[0].position == top


@pytest.mark.parametrize("count", [1, 2, 4])
@pytest.mark.parametrize("pins", list(product(POSITIONS, repeat=2)))
def test_mixed_placement_never_overlaps(count: int, pins: tuple[Position, Position]) -> None:
    box = layout_panels(count, STYLE)[0]
    art = panel_art(box, ("top-left",), head=True)
    lines = (
        Dialogue("А?"),
        Dialogue(RUSSIAN, position=pins[1]),
        Dialogue("Кто здесь?", side="right"),
    )
    panel = PanelSpec(Path("p.png"), ("Ночь.", Narration(RUSSIAN, pins[0])), lines)
    overlays = place(panel, count, art)
    assert [o.is_bubble for o in overlays] == [False] * 2 + [True] * 3
    assert (overlays[1].position, overlays[3].position) == pins
    assert overlays[4].position.endswith("right")
    assert all(contains(box.inset(STYLE.border), o.rect) for o in overlays)
    assert not any(overlap(a.rect, b.rect) for a, b in combinations(overlays, 2))


def test_rendered_page_uses_the_art(tmp_path: Path) -> None:
    box = layout_panels(1, STYLE)[0]
    art = panel_art(box, ("top-left", "top-right", "bottom-left"))
    art.save(tmp_path / "p.png")
    panel = PanelSpec(tmp_path / "p.png", ("Ночь.",))
    page = render_page(PageSpec((panel,)), STYLE, font_loader())
    (overlay,) = place(panel, art=art)
    r = overlay.rect
    assert overlay.position == "bottom-right"
    assert is_black(page, r.left, r.top) and is_black(page, r.right - 1, r.bottom - 1)


def test_font_shrinks_for_long_text() -> None:
    box = layout_panels(4, STYLE)[0]
    short = place_overlays(PanelSpec(Path("p"), ("Ночь.",)), box, STYLE, font_loader())
    long = place_overlays(PanelSpec(Path("p"), (RUSSIAN * 12,)), box, STYLE, font_loader())
    assert short[0].font_size == STYLE.font_max
    assert STYLE.font_min <= long[0].font_size < STYLE.font_max


def test_too_much_text_is_an_error_not_clipped() -> None:
    box = layout_panels(4, STYLE)[0]
    with pytest.raises(MangaPageError, match="too much text"):
        place_overlays(PanelSpec(Path("p.png"), (RUSSIAN * 200,)), box, STYLE, font_loader())


def test_panel_is_covered_with_a_center_crop(tmp_path: Path) -> None:
    # A very wide image: blue sides must be cropped, the red middle must fill.
    image = Image.new("RGB", (1000, 100), "blue")
    image.paste("red", (400, 0, 600, 100))
    image.save(tmp_path / "wide.png")
    page = render_page(PageSpec((PanelSpec(tmp_path / "wide.png"),)), STYLE, font_loader())
    box = layout_panels(1, STYLE)[0]
    inner = box.inset(STYLE.border)
    crop = page.crop((inner.left, inner.top, inner.right, inner.bottom))
    assert crop.getcolors() == [(inner.width * inner.height, (255, 0, 0))]
    assert page.getpixel((box.left, box.top)) == (0, 0, 0)
    assert page.getpixel((box.left - 1, box.top)) == (255, 255, 255)


def test_overlay_pixels_stay_inside_their_boxes(tmp_path: Path) -> None:
    image = make_image(tmp_path / "p.png")
    panel = PanelSpec(
        image, (RUSSIAN,), (Dialogue("Кто здесь?"), Dialogue("Я."), Dialogue(RUSSIAN))
    )
    page = render_page(PageSpec((panel,)), STYLE, font_loader())
    box = layout_panels(1, STYLE)[0]
    for overlay in place_overlays(panel, box, STYLE, font_loader()):
        r = overlay.rect
        colors = page.crop((r.left, r.top, r.right, r.bottom)).getcolors(2**20)
        assert colors is not None and {(0, 0, 0), (255, 255, 255)} <= {c for _, c in colors}
        page.paste("red", (r.left, r.top, r.right, r.bottom))
    inner = box.inset(STYLE.border)
    crop = page.crop((inner.left, inner.top, inner.right, inner.bottom))
    assert crop.getcolors() == [(inner.width * inner.height, (255, 0, 0))]


def test_cli_writes_pages_of_requested_size(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    images = tmp_path / "images"
    images.mkdir()
    make_image(images / "кадр.png")
    panel = {
        "image": "кадр.png",
        "narration": ["Наступила ночь."],
        "dialogue": [{"speaker": "???", "text": "Кто здесь?"}, {"text": "Who is there?"}],
    }
    spec = tmp_path / "pages.json"
    pages = {"pages": [{"panels": [panel] * n} for n in (1, 2, 3, 4)]}
    # Windows editors may add a BOM.
    spec.write_text(json.dumps(pages, ensure_ascii=False), encoding="utf-8-sig")
    out = tmp_path / "out"
    argv = ["--spec", str(spec), "--out", str(out), "--images-dir", str(images)]
    assert main([*argv, "--width", "620", "--height", "877"]) == 0
    assert sorted(p.name for p in out.iterdir()) == [f"page-0{i}.png" for i in (1, 2, 3, 4)]
    for path in out.iterdir():
        with Image.open(path) as page:
            assert page.format == "PNG"
            assert page.size == (620, 877)
    assert len(capsys.readouterr().out.splitlines()) == 4


@pytest.mark.parametrize("count", [0, 5])
def test_wrong_panel_count_is_rejected(tmp_path: Path, count: int) -> None:
    make_image(tmp_path / "p.png")
    with pytest.raises(MangaPageError, match=rf"pages\[0\]\.panels: .*1 to 4 panels, got {count}"):
        load_spec(write_spec(tmp_path, [{"image": "p.png"}] * count))
    with pytest.raises(MangaPageError, match="1 to 4 panels"):
        layout_panels(count, STYLE)


@pytest.mark.parametrize(
    ("panel", "message"),
    [
        ({"image": "missing.png"}, "file not found"),
        ({}, "image: expected a file name"),
        ({"image": "p.png", "narration": "text"}, "narration: expected a list"),
        ({"image": "p.png", "dialogue": [{"speaker": "A"}]}, "text: expected a string"),
    ],
)
def test_bad_panel_is_rejected(tmp_path: Path, panel: dict[str, object], message: str) -> None:
    make_image(tmp_path / "p.png")
    with pytest.raises(MangaPageError, match=message):
        load_spec(write_spec(tmp_path, [panel]))


@pytest.mark.parametrize("text", ["{", "[]", "{}", '{"pages": []}'])
def test_malformed_spec_is_rejected(tmp_path: Path, text: str) -> None:
    spec = tmp_path / "pages.json"
    spec.write_text(text, encoding="utf-8")
    with pytest.raises(MangaPageError):
        load_spec(spec)


def test_cli_reports_errors(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    (tmp_path / "broken.png").write_bytes(b"not an image")
    argv = ["--spec", str(write_spec(tmp_path, [{"image": "broken.png"}]))]
    argv += ["--out", str(tmp_path / "out")]
    assert main(argv) == 1
    assert "broken.png" in capsys.readouterr().err
    assert main([*argv, "--font", str(tmp_path / "none.ttf")]) == 1
    assert "load font" in capsys.readouterr().err
    assert main([*argv, "--width", "10"]) == 1
    assert "too small" in capsys.readouterr().err


def test_output_does_not_overwrite_an_input(tmp_path: Path) -> None:
    image = make_image(tmp_path / "page-01.png")
    before = image.read_bytes()
    spec = write_spec(tmp_path, [{"image": "page-01.png"}])
    assert main(["--spec", str(spec), "--out", str(tmp_path)]) == 1
    assert image.read_bytes() == before


def test_default_font_is_the_last_resort(
    monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    monkeypatch.setattr(manga_page, "SYSTEM_FONTS", ("no-such-font.ttf",))
    assert font_loader()(20).getlength("Latin") > 0
    assert "Cyrillic" in capsys.readouterr().err


# --- Tails ------------------------------------------------------------------


@pytest.mark.parametrize("count", [1, 4])
@pytest.mark.parametrize("position", POSITIONS)
def test_tail_points_away_from_the_nearest_border(
    tmp_path: Path, position: Position, count: int
) -> None:
    image = make_image(tmp_path / "p.png")
    panel = PanelSpec(image, (), (Dialogue("Кто здесь?", position=position),))
    page = render_page(PageSpec((panel,) * count), STYLE, font_loader())
    box = layout_panels(count, STYLE)[0]
    (bubble,) = place_overlays(panel, box, STYLE, font_loader())
    rect, body = bubble.rect, bubble.body
    assert bubble.tail_height > 0 and body.height == rect.height - bubble.tail_height
    assert contains(box.inset(STYLE.border), rect)
    if position.startswith("bottom"):
        assert body.bottom == rect.bottom
        tail = range(rect.top, body.top)  # from the tip to the base
        far_edge = body.bottom - 1
    else:
        assert body.top == rect.top
        tail = range(rect.bottom - 1, body.bottom - 1, -1)
        far_edge = body.top
    rows = [[x for x in range(rect.left, rect.right) if is_black(page, x, y)] for y in tail]
    drawn = [row for row in rows if row]
    assert len(drawn) >= bubble.tail_height - STYLE.outline
    # It narrows towards the tip, and the tip leans to the panel's middle.
    assert drawn[0][-1] - drawn[0][0] < drawn[-1][-1] - drawn[-1][0]
    middle = (rect.left + rect.right) / 2
    assert all((x > middle) == position.endswith("left") for x in drawn[0])
    # The body is open where the tail begins and closed on the other side.
    near_edge = body.top if position.startswith("bottom") else body.bottom - 1
    assert page.getpixel((int(middle), near_edge)) == (255, 255, 255)
    assert is_black(page, int(middle), far_edge)


@pytest.mark.parametrize("position", ["bottom-left", "bottom-right"])
def test_upward_tails_do_not_touch_overlays_above(tmp_path: Path, position: Position) -> None:
    image = make_image(tmp_path / "p.png")
    lines = tuple(Dialogue(text, position=position) for text in ("Раз.", RUSSIAN, "Три."))
    panel = PanelSpec(image, (Narration(RUSSIAN, position),), lines)
    box = layout_panels(4, STYLE)[0]
    overlays = place_overlays(panel, box, STYLE, font_loader())
    assert all(a.rect.bottom < b.rect.top for a, b in pairwise(overlays))
    page = render_page(PageSpec((panel,) * 4), STYLE, font_loader())
    for above, below in pairwise(overlays):
        left = max(above.rect.left, below.rect.left)
        right = min(above.rect.right, below.rect.right)
        gap = page.crop((left, above.rect.bottom, right, below.rect.top))
        assert gap.getcolors() == [(gap.width * gap.height, (255, 0, 0))]


# --- Reading direction ------------------------------------------------------


@pytest.mark.parametrize(
    ("direction", "count", "expected"),
    [
        # Page 1240 px: margin 50, gutter 20, so columns start at 50 and 630.
        ("ltr", 1, [(50, 1190)]),
        ("ltr", 2, [(50, 1190), (50, 1190)]),
        ("ltr", 3, [(50, 1190), (50, 610), (630, 1190)]),
        ("ltr", 4, [(50, 610), (630, 1190), (50, 610), (630, 1190)]),
        ("rtl", 1, [(50, 1190)]),
        ("rtl", 2, [(50, 1190), (50, 1190)]),
        ("rtl", 3, [(50, 1190), (630, 1190), (50, 610)]),
        ("rtl", 4, [(630, 1190), (50, 610), (630, 1190), (50, 610)]),
    ],
)
def test_reading_direction_orders_columns(
    direction: ReadingDirection, count: int, expected: list[tuple[int, int]]
) -> None:
    boxes = layout_panels(count, STYLE, direction)
    assert [(b.left, b.right) for b in boxes] == expected
    # Rows do not depend on the direction.
    rows = [(b.top, b.bottom) for b in boxes]
    assert rows == [(b.top, b.bottom) for b in layout_panels(count, STYLE)]


def test_rtl_page_draws_the_first_panel_on_the_right(tmp_path: Path) -> None:
    colors = ("red", "lime", "blue", "yellow")
    panels = tuple(PanelSpec(make_image(tmp_path / f"{c}.png", color=c)) for c in colors)
    page = render_page(PageSpec(panels, reading_direction="rtl"), STYLE, font_loader())
    centers = [(900, 400), (300, 400), (900, 1300), (300, 1300)]
    assert [page.getpixel(c) for c in centers] == [ImageColor.getrgb(c) for c in colors]


def test_rtl_prefers_right_corners_only_as_a_tie_break() -> None:
    box = layout_panels(1, STYLE)[0]
    panel = PanelSpec(Path("p.png"), ("Ночь.",), (Dialogue("Кто здесь?"), Dialogue("Я.")))

    def positions(art: Image.Image | None, spec: PanelSpec = panel) -> list[Position]:
        overlays = place_overlays(spec, box, STYLE, font_loader(), art, "rtl")
        return [o.position for o in overlays]

    assert positions(None) == ["top-right", "top-left", "top-right"]
    # Art still decides: a busy right side is left alone, whatever the direction.
    art = panel_art(box, ("top-right", "bottom-right"))
    assert positions(art, narrate("Ночь.")) == ["top-left"]
    art = panel_art(box, ("top-left", "top-right", "bottom-right"))
    assert positions(art, narrate("Ночь.")) == ["bottom-left"]


# --- Webtoon ----------------------------------------------------------------


def test_webtoon_strip_geometry() -> None:
    sizes = [(800, 600), (600, 800), (500, 500), (832, 1216), (1216, 832), (1920, 1080)]
    strip, boxes = layout_webtoon(sizes, STYLE)
    assert (strip.width, strip.margin, strip.gutter) == (1240, STYLE.margin, STYLE.gutter)
    assert all((b.left, b.right) == (50, 1190) for b in boxes)
    assert boxes[0].top == strip.margin
    assert all(b.top - a.bottom == strip.gutter for a, b in pairwise(boxes))
    assert strip.height == boxes[-1].bottom + strip.margin
    for (width, height), box in zip(sizes, boxes, strict=True):
        art = box.inset(strip.border)
        assert abs(art.height - art.width * height / width) <= 0.5


def test_webtoon_clamps_extreme_proportions() -> None:
    strip, (wide, tall) = layout_webtoon([(5000, 100), (100, 5000)], STYLE)
    wide_art, tall_art = wide.inset(strip.border), tall.inset(strip.border)
    assert wide_art.height == round(wide_art.width / 3)
    assert tall_art.height == tall_art.width * 3


def test_webtoon_sizes_do_not_depend_on_page_height() -> None:
    results = [layout_webtoon([(4, 3)], PageStyle.for_page(1240, h)) for h in (400, 1754)]
    assert results[0] == results[1]


def test_webtoon_shows_the_whole_image(tmp_path: Path) -> None:
    image = Image.new("RGB", (400, 200), "red")
    image.paste("blue", (0, 0, 40, 200))
    image.paste("lime", (360, 0, 400, 200))
    image.save(tmp_path / "p.png")
    page = render_page(
        PageSpec((PanelSpec(tmp_path / "p.png"),), layout="webtoon"), STYLE, font_loader()
    )
    strip, (box,) = layout_webtoon([(400, 200)], STYLE)
    assert page.size == (strip.width, strip.height)
    inner = box.inset(strip.border)
    y = (inner.top + inner.bottom) // 2
    assert page.getpixel((inner.left, y)) == (0, 0, 255)
    assert page.getpixel((inner.right - 1, y)) == (0, 255, 0)
    assert is_black(page, box.left, y) and is_black(page, box.right - 1, y)


def test_webtoon_respects_exif_rotation(tmp_path: Path) -> None:
    exif = Image.Exif()
    exif[0x0112] = 6  # stored on its side: 300x600 when shown
    Image.new("RGB", (600, 300), "red").save(tmp_path / "p.jpg", exif=exif)
    page = render_page(
        PageSpec((PanelSpec(tmp_path / "p.jpg"),), layout="webtoon"), STYLE, font_loader()
    )
    assert page.height == layout_webtoon([(300, 600)], STYLE)[0].height


@pytest.mark.parametrize("direction", ["ltr", "rtl"])
def test_webtoon_text_never_overlaps(direction: ReadingDirection) -> None:
    sizes = [(16, 9), (3, 4), (1, 1), (3, 1), (2, 3)]
    strip, boxes = layout_webtoon(sizes, STYLE)
    lines = (Dialogue("А?"), Dialogue(RUSSIAN, position="bottom-left"), Dialogue("Нет!"))
    panel = PanelSpec(Path("p.png"), (RUSSIAN,), lines)
    for box in boxes:
        art = panel_art(box, ("top-left",), head=True)
        overlays = place_overlays(panel, box, strip, font_loader(), art, direction)
        assert len(overlays) == 4
        assert all(contains(box.inset(strip.border), o.rect) for o in overlays)
        assert not any(overlap(a.rect, b.rect) for a, b in combinations(overlays, 2))


@pytest.mark.parametrize("count", [0, 17])
def test_webtoon_panel_limit(tmp_path: Path, count: int) -> None:
    make_image(tmp_path / "p.png")
    panels: list[dict[str, object]] = [{"image": "p.png"}] * count
    where = rf"pages\[0\]\.panels: .*1 to 16 panels, got {count}"
    with pytest.raises(MangaPageError, match=where):
        load_spec(write_spec(tmp_path, panels, layout="webtoon"))
    with pytest.raises(MangaPageError, match="1 to 16 panels"):
        layout_webtoon([(4, 3)] * count, STYLE)


# --- Art style --------------------------------------------------------------


def gradient(path: Path) -> Image.Image:
    image = Image.merge("RGB", [Image.linear_gradient("L").rotate(a) for a in (0, 90, 180)])
    image.save(path)
    return image


@pytest.mark.parametrize("layout", LAYOUTS)
@pytest.mark.parametrize("style", ART_STYLES)
def test_style_filters_the_art_under_the_border(
    tmp_path: Path, style: ArtStyle, layout: Layout
) -> None:
    source = gradient(tmp_path / "p.png")
    page = render_page(
        PageSpec((PanelSpec(tmp_path / "p.png"),), layout=layout, style=style),
        STYLE,
        font_loader(),
    )
    strip, boxes = layout_webtoon([source.size], STYLE)
    box = boxes[0] if layout == "webtoon" else layout_panels(1, STYLE)[0]
    size = (strip.width, strip.height) if layout == "webtoon" else (STYLE.width, STYLE.height)
    inner = box.inset(STYLE.border)
    # Built by hand from the old drawing steps, so "none" is pinned to the old output.
    art = ImageOps.fit(source, (inner.width, inner.height), Image.Resampling.LANCZOS)
    if style == "bw_screentone":
        art = screentone.apply_screentone(art, style)
        colors = art.getcolors()
        assert colors is not None and {c for _, c in colors} == {(0, 0, 0), (255, 255, 255)}
    expected = Image.new("RGB", size, "white")
    expected.paste("black", (box.left, box.top, box.right, box.bottom))
    expected.paste(art, (inner.left, inner.top))
    assert page.size == size
    assert ImageChops.difference(page, expected).getbbox() is None


def test_text_is_drawn_over_the_screentone(tmp_path: Path) -> None:
    gradient(tmp_path / "p.png")
    panel = PanelSpec(
        tmp_path / "p.png",
        (Narration(RUSSIAN, "top-left"),),
        (Dialogue(RUSSIAN, position="bottom-right"),),
    )
    plain, toned = (
        render_page(PageSpec((panel,), style=style), STYLE, font_loader())
        for style in ("none", "bw_screentone")
    )
    overlays = place_overlays(panel, layout_panels(1, STYLE)[0], STYLE, font_loader())
    for overlay in overlays:
        # Inside the outline and the rounded corners there is no art at all.
        r = overlay.body.inset(overlay.font_size // 2)
        crops = [page.crop((r.left, r.top, r.right, r.bottom)) for page in (plain, toned)]
        assert ImageChops.difference(*crops).getbbox() is None
        assert crops[0].getextrema() == ((0, 255),) * 3


def test_placement_sees_the_styled_art(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    gradient(tmp_path / "p.png")
    seen: list[Image.Image] = []

    class Spy(manga_page.PanelArt):
        def __init__(self, image: Image.Image) -> None:
            seen.append(image)
            super().__init__(image)

    monkeypatch.setattr(manga_page, "PanelArt", Spy)
    panel = PanelSpec(tmp_path / "p.png", ("Ночь.",))
    render_page(PageSpec((panel,), style="bw_screentone"), STYLE, font_loader())
    (art,) = seen
    colors = art.getcolors()
    assert colors is not None and {c for _, c in colors} == {(0, 0, 0), (255, 255, 255)}


# --- Page fields and flags --------------------------------------------------


@pytest.mark.parametrize("field", ["reading_direction", "layout", "style"])
@pytest.mark.parametrize("value", ["RTL", "manga", "", None, 1, True, ["grid"], {}])
def test_bad_page_field_is_rejected(tmp_path: Path, field: str, value: object) -> None:
    make_image(tmp_path / "p.png")
    spec = write_spec(tmp_path, [{"image": "p.png"}], **{field: value})
    with pytest.raises(MangaPageError, match=rf"^pages\[0\]\.{field}: expected one of "):
        load_spec(spec)


def test_old_spec_keeps_the_old_behaviour(tmp_path: Path) -> None:
    image = make_image(tmp_path / "p.png")
    # Unknown page fields were ignored and still are.
    (page,) = load_spec(write_spec(tmp_path, [{"image": "p.png"}], title="Глава 1"))
    assert page == PageSpec((PanelSpec(image),))
    assert (page.reading_direction, page.layout, page.style) == ("ltr", "grid", "none")


def test_spec_wins_over_defaults(tmp_path: Path) -> None:
    make_image(tmp_path / "p.png")
    panels: list[dict[str, object]] = [{"image": "p.png"}]
    own = {"reading_direction": "ltr", "layout": "grid", "style": "none"}
    for fields, expected in (({}, ("rtl", "webtoon", "color")), (own, ("ltr", "grid", "none"))):
        (page,) = load_spec(
            write_spec(tmp_path, panels, **fields),
            reading_direction="rtl",
            layout="webtoon",
            style="color",
        )
        assert (page.reading_direction, page.layout, page.style) == expected


def test_cli_flags_are_defaults_for_the_spec(tmp_path: Path) -> None:
    for color in ("red", "gray"):
        make_image(tmp_path / f"{color}.png", color=color)
    panels = [{"image": "red.png"}, {"image": "red.png"}, {"image": "gray.png"}]
    own = {"reading_direction": "ltr", "layout": "grid", "style": "none"}
    spec = tmp_path / "pages.json"
    spec.write_text(json.dumps({"pages": [{"panels": panels}, {"panels": panels, **own}]}))
    out = tmp_path / "out"
    argv = ["--spec", str(spec), "--out", str(out), "--width", "400", "--height", "600"]
    flags = ["--reading-direction", "rtl", "--style", "bw_screentone"]
    assert main([*argv, *flags]) == 0
    with Image.open(out / "page-01.png") as flagged, Image.open(out / "page-02.png") as plain:
        # The last panel is on the left in rtl, and its grey turns into dots.
        colors = flagged.crop((30, 320, 180, 560)).getcolors()
        assert colors is not None and {c for _, c in colors} == {(0, 0, 0), (255, 255, 255)}
        assert plain.getpixel((100, 450)) == (255, 0, 0)
        assert plain.getpixel((300, 450)) == (128, 128, 128)
    assert main([*argv, "--layout", "webtoon"]) == 0
    with Image.open(out / "page-01.png") as strip, Image.open(out / "page-02.png") as plain:
        assert strip.width == 400 and strip.height > 600
        assert plain.size == (400, 600)


def test_height_flag_does_not_matter_for_webtoon(tmp_path: Path) -> None:
    make_image(tmp_path / "p.png")
    spec = write_spec(tmp_path, [{"image": "p.png"}] * 5, layout="webtoon")
    sizes = []
    for height in ("10", "2000"):
        argv = ["--spec", str(spec), "--out", str(tmp_path / "out"), "--width", "400"]
        assert main([*argv, "--height", height]) == 0
        with Image.open(tmp_path / "out" / "page-01.png") as page:
            sizes.append(page.size)
    assert sizes[0] == sizes[1]


@pytest.mark.parametrize("flag", ["--reading-direction", "--layout", "--style"])
def test_cli_rejects_unknown_flag_values(
    tmp_path: Path, flag: str, capsys: pytest.CaptureFixture[str]
) -> None:
    with pytest.raises(SystemExit):
        main(["--spec", "x.json", "--out", str(tmp_path), flag, "bad"])
    assert "invalid choice" in capsys.readouterr().err


# --- Sound effects ----------------------------------------------------------


def load_sfx(tmp_path: Path, sfx: object) -> tuple[Sfx | str, ...]:
    make_image(tmp_path / "p.png")
    (page,) = load_spec(write_spec(tmp_path, [{"image": "p.png", "sfx": sfx}]))
    return page.panels[0].sfx


def put_sfx(
    *sfx: Sfx | str,
    count: int = 1,
    overlays: Sequence[manga_page.Overlay] = (),
    art: Image.Image | None = None,
    direction: ReadingDirection = "ltr",
) -> list[SfxOverlay]:
    box = layout_panels(count, STYLE)[0]
    panel = PanelSpec(Path("p.png"), sfx=sfx)
    return place_sfx(panel, box, STYLE, sfx_font_loader(), overlays, art, direction)


def corner_of(rect: Rect, area: Rect) -> Position | None:
    """The corner of the area that the box touches, if any."""
    touches: dict[Position, bool] = {
        "top-left": rect.top == area.top and rect.left == area.left,
        "top-right": rect.top == area.top and rect.right == area.right,
        "bottom-left": rect.bottom == area.bottom and rect.left == area.left,
        "bottom-right": rect.bottom == area.bottom and rect.right == area.right,
    }
    return next((position for position, touching in touches.items() if touching), None)


def text_area(count: int = 1) -> Rect:
    return layout_panels(count, STYLE)[0].inset(STYLE.border + STYLE.gutter // 2)


@pytest.mark.parametrize(
    ("sfx", "expected"),
    [
        (None, ()),
        ([], ()),
        ("БАМ!", (Sfx("БАМ!"),)),
        (["ТОП", " ТОП "], (Sfx("ТОП"), Sfx("ТОП"))),
        ([{"text": "BANG"}], (Sfx("BANG"),)),
        ([{"text": "БАМ", "position": "bottom-left"}], (Sfx("БАМ", "bottom-left"),)),
        # The shape of contracts/manga_chapter.schema.json.
        (
            [{"text": "шшш", "style": "ambient", "anchor": "top-right"}, "ТОП"],
            (Sfx("шшш", "top-right"), Sfx("ТОП")),
        ),
        ([{"text": "шшш", "style": "", "anchor": "near the door"}], (Sfx("шшш"),)),
        ([{"text": "шшш", "style": "", "anchor": ""}], (Sfx("шшш"),)),
        (
            [{"text": "А", "position": "top-left", "anchor": "top-left"}],
            (Sfx("А", "top-left"),),
        ),
        ([{"text": "А", "position": "top-left", "anchor": "center"}], (Sfx("А", "top-left"),)),
        # Empty text is dropped, as in narration.
        (" ", ()),
        (["", {"text": " "}, "ТОП"], (Sfx("ТОП"),)),
    ],
)
def test_sfx_forms(tmp_path: Path, sfx: object, expected: tuple[Sfx, ...]) -> None:
    assert load_sfx(tmp_path, sfx) == expected


def test_contract_example_sfx_is_accepted(tmp_path: Path) -> None:
    path = CONTRACTS_DIR / "examples" / "manga_chapter.json"
    chapter = json.loads(path.read_text(encoding="utf-8"))
    items = [panel["sfx"] for page in chapter["pages"] for panel in page["panels"]]
    assert any(items)
    for item in items:
        assert len(load_sfx(tmp_path, item)) == len(item)


@pytest.mark.parametrize(
    ("sfx", "message"),
    [
        (1, ": expected a string, a list or null"),
        (False, ": expected a string, a list or null"),
        ({"text": "А"}, ": expected a string, a list or null"),
        ([None], "[0]: expected a string or an object"),
        (["А", 5], "[1]: expected a string or an object"),
        ([["А"]], "[0]: expected a string or an object"),
        (["А", {}], "[1].text: expected a string"),
        (["А", {"text": 5}], "[1].text: expected a string"),
        ([{"text": None}], "[0].text: expected a string"),
        ([{"text": "А", "style": 1}], "[0].style: expected a string"),
        ([{"text": "А", "anchor": None}], "[0].anchor: expected a string"),
        (
            [{"text": "А", "position": "middle"}],
            "[0].position: expected one of top-left, top-right, bottom-left, bottom-right, "
            "got 'middle'",
        ),
        ([{"text": "А", "position": None}], "[0].position: expected one of "),
        ([{"text": "А", "positon": "top-left"}], "[0].positon: unknown field"),
        (
            [{"text": "А", "position": "top-left", "anchor": "top-right"}],
            '[0].position: "top-left" contradicts anchor "top-right"',
        ),
    ],
)
def test_bad_sfx_is_rejected(tmp_path: Path, sfx: object, message: str) -> None:
    make_image(tmp_path / "p.png")
    spec = write_spec(tmp_path, [{"image": "p.png"}, {"image": "p.png", "sfx": sfx}])
    with pytest.raises(MangaPageError) as caught:
        load_spec(spec)
    assert str(caught.value).startswith(f"pages[0].panels[1].sfx{message}")


def test_empty_sfx_changes_nothing(tmp_path: Path) -> None:
    gradient(tmp_path / "p.png")
    panel: dict[str, object] = {
        "image": "p.png",
        "narration": ["Ночь."],
        "dialogue": [{"text": "Кто здесь?"}],
    }
    pages = []
    for i, extra in enumerate(({}, {"sfx": None}, {"sfx": []}, {"sfx": [" "]})):
        out = tmp_path / f"out-{i}"
        spec = write_spec(tmp_path, [{**panel, **extra}])
        assert main(["--spec", str(spec), "--out", str(out), "--width", "400"]) == 0
        pages.append((out / "page-01.png").read_bytes())
    assert len(set(pages)) == 1


def sfx_extent(
    text: str, font: manga_page.Font, effect: SfxOverlay
) -> tuple[float, float, int, int]:
    """Left and right of the outlined text by the font's metrics, then of its actual ink."""
    _, stroke = manga_page._sfx_strokes(font, effect.font_size)
    left, _, right, _ = font.getbbox(text, stroke_width=stroke)
    origin = 2 * effect.font_size  # room for ink on every side of the drawing origin
    canvas = Image.new("L", (effect.rect.width + 2 * origin, effect.rect.height + 2 * origin))
    ImageDraw.Draw(canvas).text(
        (origin, origin), text, font=font, fill=255, stroke_width=stroke, stroke_fill=255
    )
    ink = canvas.getbbox()
    assert ink is not None
    return left, right, ink[0] - origin, ink[2] - origin


@pytest.mark.parametrize("bold", [True, False])
@pytest.mark.parametrize("color", ["white", "black", "red"])
@pytest.mark.parametrize("text", ["БАМ!", "Щёлк", "CRASH", "gjpqy"])
def test_sfx_is_drawn_with_an_outline_inside_its_box(
    tmp_path: Path, text: str, color: str, bold: bool
) -> None:
    image = make_image(tmp_path / "p.png", color=color)
    load = sfx_font_loader() if bold else font_loader()
    plain, panel = PanelSpec(image), PanelSpec(image, sfx=(text,))
    before, after = (
        render_page(PageSpec((p,)), STYLE, font_loader(), load) for p in (plain, panel)
    )
    (effect,) = place_sfx(panel, layout_panels(1, STYLE)[0], STYLE, load)
    r = effect.rect
    colors = after.crop((r.left, r.top, r.right, r.bottom)).getcolors(2**20)
    assert colors is not None
    counts = {c: n for n, c in colors}
    assert min(counts[(0, 0, 0)], counts[(255, 255, 255)]) > r.width * r.height * 0.05
    changed = ImageChops.difference(before, after).getbbox()
    assert changed is not None and contains(r, Rect(*changed))
    if color != "black":  # the outline cannot be seen on black
        assert max(changed[1] - r.top, r.bottom - changed[3]) <= 2
        # At the sides the box also holds the blank margins of the letters, which
        # depend on the font: it is as wide as the font says, and the ink is where
        # the same text drawn on its own has it.
        left, right, ink_left, ink_right = sfx_extent(text, load(effect.font_size), effect)
        assert abs(r.width - (right - left)) <= 2
        assert abs((changed[0] - r.left) - (ink_left - left)) <= 2
        assert abs((r.right - changed[2]) - (right - ink_right)) <= 2


def test_sfx_is_larger_than_dialogue() -> None:
    (effect,) = put_sfx("БАМ!")
    assert effect.font_size >= 1.6 * STYLE.font_max


@pytest.mark.parametrize("position", POSITIONS)
def test_pinned_sfx_keeps_its_corner(position: Position) -> None:
    art = panel_art(layout_panels(1, STYLE)[0], (position,), head=True)
    (effect, other) = put_sfx("ТОП", Sfx("БАМ!", position), art=art)
    assert corner_of(other.rect, text_area()) == position
    assert corner_of(effect.rect, text_area()) != position


@pytest.mark.parametrize("position", POSITIONS)
def test_pinned_sfx_moves_next_to_a_taken_corner(position: Position) -> None:
    caption = place(narrate(Narration("Ночь.", position)))
    (effect,) = put_sfx(Sfx("БАМ!", position), overlays=caption)
    area, rect = text_area(), effect.rect
    assert not overlap(rect, caption[0].rect)
    assert (rect.left + rect.right < area.left + area.right) == position.endswith("left")
    assert (rect.top + rect.bottom < area.top + area.bottom) == position.startswith("top")


@pytest.mark.parametrize("toned", [False, True])
@pytest.mark.parametrize("clean", POSITIONS)
def test_auto_sfx_finds_the_clean_corner(clean: Position, toned: bool) -> None:
    box = layout_panels(1, STYLE)[0]
    art = panel_art(box, tuple(p for p in POSITIONS if p != clean))
    if toned:
        art = as_screentone(art)
    (effect,) = put_sfx("БАМ!", art=art)
    rect, inner = effect.rect, box.inset(STYLE.border)
    assert (rect.left + rect.right < inner.left + inner.right) == clean.endswith("left")
    assert (rect.top + rect.bottom < inner.top + inner.bottom) == clean.startswith("top")


@pytest.mark.parametrize("count", [1, 2, 4])
def test_auto_sfx_keeps_off_the_head(count: int) -> None:
    box = layout_panels(count, STYLE)[0]
    inner = box.inset(STYLE.border)
    head = Rect(
        inner.left + round(inner.width * 0.3),
        inner.top + round(inner.height * 0.08),
        inner.left + round(inner.width * 0.7),
        inner.top + round(inner.height * 0.45),
    )
    for effect in put_sfx("БАМ!", "ТОП", count=count, art=panel_art(box, head=True)):
        assert not overlap(effect.rect, head)


def test_auto_sfx_on_a_blank_panel_follows_the_reading_direction() -> None:
    for direction, corner in (("ltr", "top-left"), ("rtl", "top-right")):
        (effect,) = put_sfx("БАМ!", direction=direction)
        assert corner_of(effect.rect, text_area()) == corner


@pytest.mark.parametrize("direction", ["ltr", "rtl"])
@pytest.mark.parametrize("layout", LAYOUTS)
@pytest.mark.parametrize("pin", [None, *POSITIONS])
def test_sfx_never_overlaps_text(
    pin: Position | None, layout: Layout, direction: ReadingDirection
) -> None:
    if layout == "webtoon":
        style, boxes = layout_webtoon([(3, 1), (3, 4)], STYLE)
    else:
        style, boxes = STYLE, [layout_panels(count, STYLE, direction)[-1] for count in (1, 2, 4)]
    lines = (Dialogue("А?"), Dialogue(RUSSIAN, position="bottom-left"), Dialogue("Нет!"))
    effects = (Sfx("БАМ!", pin), Sfx("ТОП", pin), "CRASH")
    panel = PanelSpec(Path("p.png"), (RUSSIAN,), lines, effects)
    for box in boxes:
        art = panel_art(box, ("top-left",), head=True)
        overlays = place_overlays(panel, box, style, font_loader(), art, direction)
        placed = place_sfx(panel, box, style, sfx_font_loader(), overlays, art, direction)
        assert [effect.text for effect in placed] == ["БАМ!", "ТОП", "CRASH"]
        rects = [effect.rect for effect in placed]
        assert all(contains(box.inset(style.border), rect) for rect in rects)
        # Growing each box by a pixel proves there is a gap.
        others = [overlay.rect for overlay in overlays]
        assert not any(overlap(a.inset(-1), b) for a in rects for b in others)
        assert not any(overlap(a.inset(-1), b) for a, b in combinations(rects, 2))


def test_long_sfx_shrinks() -> None:
    (effect,) = put_sfx("БА" + "А" * 30 + "М!", count=4)
    assert STYLE.font_min <= effect.font_size < STYLE.font_max * 1.6
    assert contains(text_area(4), effect.rect)


def test_sfx_without_room_is_an_error() -> None:
    with pytest.raises(MangaPageError, match=r"no room for sfx in the panel with p\.png"):
        put_sfx("А" * 500)
    area = text_area()
    taken = manga_page.Overlay(area, ("А",), STYLE.font_max, False, "top-left")
    with pytest.raises(MangaPageError, match=r"no room for sfx in the panel with p\.png"):
        put_sfx("БАМ!", overlays=[taken])


@pytest.mark.parametrize("direction", ["ltr", "rtl"])
@pytest.mark.parametrize("layout", LAYOUTS)
@pytest.mark.parametrize("style", ART_STYLES)
def test_sfx_is_drawn_over_every_kind_of_page(
    tmp_path: Path, style: ArtStyle, layout: Layout, direction: ReadingDirection
) -> None:
    source = gradient(tmp_path / "p.png")
    panel = PanelSpec(tmp_path / "p.png", ("Ночь.",), (Dialogue("Кто здесь?"),), ("БАМ!",))
    page_style = PageStyle.for_page(600, 800)
    before, after = (
        render_page(PageSpec((p, p), direction, layout, style), page_style, font_loader())
        for p in (replace(panel, sfx=()), panel)
    )
    if layout == "webtoon":
        page_style, boxes = layout_webtoon([source.size] * 2, page_style)
    else:
        boxes = layout_panels(2, page_style, direction)
    changed = ImageChops.difference(before, after)
    for box in boxes:
        inner = box.inset(page_style.border)
        art = ImageOps.fit(source, (inner.width, inner.height), Image.Resampling.LANCZOS)
        if style != "none":
            art = screentone.apply_screentone(art, style)
        overlays = place_overlays(panel, box, page_style, font_loader(), art, direction)
        (effect,) = place_sfx(panel, box, page_style, font_loader(), overlays, art, direction)
        r = effect.rect
        pixels = after.crop((r.left, r.top, r.right, r.bottom)).getcolors(2**20)
        assert pixels is not None and {(0, 0, 0), (255, 255, 255)} <= {c for _, c in pixels}
        changed.paste("black", (r.left, r.top, r.right, r.bottom))
    # Nothing but the sound effects differs.
    assert changed.getbbox() is None


def test_cli_draws_sfx(tmp_path: Path) -> None:
    make_image(tmp_path / "p.png")
    pages = []
    font = font_loader()(10)
    # Without system fonts there is no file to pass.
    has_file = isinstance(font, ImageFont.FreeTypeFont) and isinstance(font.path, str)
    own_font = ["--font", str(font.path)] if has_file else []
    for sfx, flags in ((None, []), ("БАМ!", []), ("БАМ!", own_font)):
        spec = write_spec(tmp_path, [{"image": "p.png", "sfx": sfx}])
        assert main(["--spec", str(spec), "--out", str(tmp_path / "out"), *flags]) == 0
        pages.append((tmp_path / "out" / "page-01.png").read_bytes())
    assert pages[0] != pages[1] and pages[0] != pages[2]


def test_sfx_font_falls_back_to_the_regular_one(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(manga_page, "BOLD_SYSTEM_FONTS", ("no-such-font.ttf",))
    assert sfx_font_loader()(20).getname() == font_loader()(20).getname()

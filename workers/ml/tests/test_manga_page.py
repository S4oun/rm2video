import json
from itertools import combinations
from pathlib import Path

import pytest
from PIL import Image

from rm2v_ml import manga_page
from rm2v_ml.manga_page import (
    Dialogue,
    MangaPageError,
    PageSpec,
    PageStyle,
    PanelSpec,
    Rect,
    Side,
    font_loader,
    layout_panels,
    load_spec,
    main,
    place_overlays,
    render_page,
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


def write_spec(folder: Path, panels: list[dict[str, object]]) -> Path:
    path = folder / "pages.json"
    spec = {"pages": [{"panels": panels}]}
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

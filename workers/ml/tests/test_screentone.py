from pathlib import Path

import pytest
from PIL import Image, ImageDraw

from rm2v_ml.screentone import ScreentoneError, apply_screentone, main

BLACK = (0, 0, 0)
WHITE = (255, 255, 255)
TURQUOISE = (64, 200, 190)


def colors(image: Image.Image) -> set[tuple[int, int, int]]:
    found = image.getcolors(2**24)
    assert found is not None
    return {color for _, color in found}  # type: ignore[misc]


def ink_share(image: Image.Image) -> float:
    histogram = image.convert("L").histogram()
    return histogram[0] / (image.width * image.height)


def panel() -> Image.Image:
    """White paper, a turquoise area, a cyan-tinted light area, black lines."""
    image = Image.new("RGB", (160, 120), WHITE)
    draw = ImageDraw.Draw(image)
    draw.rectangle((80, 0, 159, 59), fill=TURQUOISE)
    draw.rectangle((80, 60, 159, 119), fill=(225, 255, 255))
    draw.line((0, 30, 159, 30), fill=(20, 25, 30), width=3)
    draw.line((40, 0, 40, 119), fill=BLACK, width=1)
    return image


def test_is_deterministic_and_keeps_the_input() -> None:
    image = panel()
    before = image.tobytes()
    assert apply_screentone(image).tobytes() == apply_screentone(image.copy()).tobytes()
    assert image.tobytes() == before


def test_color_cast_is_removed() -> None:
    result = apply_screentone(panel())
    assert result.mode == "RGB"
    assert result.size == (160, 120)
    assert colors(result) == {BLACK, WHITE}


def test_lines_stay_black_and_paper_stays_white() -> None:
    result = apply_screentone(panel())
    assert colors(result.crop((0, 29, 160, 32))) == {BLACK}
    assert colors(result.crop((40, 0, 41, 120))) == {BLACK}
    assert colors(result.crop((0, 40, 39, 120))) == {WHITE}
    assert colors(result.crop((82, 62, 160, 120))) == {WHITE}


def test_thin_gray_line_is_not_broken_into_dots() -> None:
    image = Image.new("RGB", (64, 64), WHITE)
    ImageDraw.Draw(image).line((0, 20, 63, 20), fill=(130, 130, 130), width=2)
    result = apply_screentone(image)
    row = [result.getpixel((x, 20)) for x in range(64)]
    assert set(row) == {BLACK}


def test_tone_border_gets_no_outline() -> None:
    image = Image.new("RGB", (64, 64), WHITE)
    image.paste((140, 140, 140), (32, 0, 64, 64))
    flat = apply_screentone(Image.new("RGB", (64, 64), (140, 140, 140)))
    box = (32, 0, 64, 64)
    assert apply_screentone(image).crop(box).tobytes() == flat.crop(box).tobytes()


def test_dots_are_regular_and_grow_with_darkness() -> None:
    shares = []
    for tone in (210, 170, 130, 90):
        result = apply_screentone(Image.new("RGB", (64, 64), (tone,) * 3), cell=8)
        assert colors(result) == {BLACK, WHITE}
        assert result.crop((0, 0, 56, 56)).tobytes() == result.crop((8, 8, 64, 64)).tobytes()
        shares.append(ink_share(result))
        assert shares[-1] == pytest.approx((225 - tone) / (225 - 60), abs=0.02)
    assert shares == sorted(set(shares))


def test_cell_and_levels_change_the_result() -> None:
    image = Image.new("RGB", (64, 64), (140, 140, 140))
    assert apply_screentone(image, cell=16).tobytes() != apply_screentone(image).tobytes()
    assert colors(apply_screentone(image, white=140)) == {WHITE}
    assert colors(apply_screentone(image, black=140)) == {BLACK}


def test_color_mode_keeps_colors() -> None:
    image = panel()
    result = apply_screentone(image, "color")
    assert result.tobytes() == image.tobytes()
    assert result is not image


def test_transparency_is_flattened_on_white() -> None:
    rgba = Image.new("RGBA", (20, 10), (0, 0, 0, 0))
    rgba.paste((255, 0, 0, 255), (10, 0, 20, 10))
    palette = Image.new("P", (20, 10), 0)
    palette.putpalette([0, 0, 0, 255, 0, 0])
    palette.paste(1, (10, 0, 20, 10))
    palette.info["transparency"] = 0
    for image in (rgba, palette):
        result = apply_screentone(image, "color")
        assert result.mode == "RGB"
        assert result.getpixel((0, 0)) == WHITE
        assert result.getpixel((15, 5)) == (255, 0, 0)


@pytest.mark.parametrize(("mode", "value"), [("L", 128), ("LA", (128, 255)), ("I;16", 128 * 256)])
def test_grayscale_inputs(mode: str, value: int | tuple[int, int]) -> None:
    image = Image.new(mode, (32, 32), value)
    assert colors(apply_screentone(image, "color")) == {(128, 128, 128)}
    assert colors(apply_screentone(image)) == {BLACK, WHITE}


def test_exif_orientation_is_applied() -> None:
    image = Image.new("RGB", (20, 10), WHITE)
    image.getexif()[0x0112] = 6
    assert apply_screentone(image).size == (10, 20)
    assert apply_screentone(image, "color").size == (10, 20)


def test_single_pixel() -> None:
    assert apply_screentone(Image.new("RGB", (1, 1), WHITE)).getpixel((0, 0)) == WHITE


@pytest.mark.parametrize("mode", ["", "sepia", "BW_SCREENTONE"])
def test_unknown_mode_is_rejected(mode: str) -> None:
    with pytest.raises(ValueError, match="unknown mode"):
        apply_screentone(panel(), mode)


@pytest.mark.parametrize(
    "params",
    [{"cell": 3}, {"cell": 65}, {"black": -1}, {"white": 256}, {"black": 200, "white": 200}],
)
def test_bad_parameters_are_rejected(params: dict[str, int]) -> None:
    with pytest.raises(ScreentoneError, match="must"):
        apply_screentone(panel(), **params)


@pytest.mark.parametrize("mode", ["bw_screentone", "color"])
def test_cli_converts_a_file(tmp_path: Path, mode: str) -> None:
    source = tmp_path / "кадр.png"
    panel().save(source)
    out = tmp_path / "new" / "deep" / "out.png"
    assert main(["--in", str(source), "--out", str(out), "--mode", mode]) == 0
    with Image.open(out) as result:
        assert result.tobytes() == apply_screentone(panel(), mode).tobytes()


def test_cli_converts_a_folder(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    source = tmp_path / "in"
    source.mkdir()
    panel().save(source / "a.png")
    panel().save(source / "b.jpg")
    (source / "notes.txt").write_text("not an image")
    out = tmp_path / "out"
    assert main(["--in", str(source), "--out", str(out)]) == 0
    assert sorted(p.name for p in out.iterdir()) == ["a.png", "b.png"]
    assert len(capsys.readouterr().out.splitlines()) == 2

    panel().save(source / "a.jpg")
    assert main(["--in", str(source), "--out", str(out)]) == 1
    assert "would both become a.png" in capsys.readouterr().err


@pytest.mark.parametrize(
    "argv", [[], ["--in", "a.png"], ["--in", "a.png", "--out", "b.png", "--mode", "sepia"]]
)
def test_cli_rejects_bad_arguments(argv: list[str], capsys: pytest.CaptureFixture[str]) -> None:
    with pytest.raises(SystemExit) as e:
        main(argv)
    assert e.value.code == 2
    assert "error:" in capsys.readouterr().err


def test_cli_reports_errors(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    good, broken = tmp_path / "good.png", tmp_path / "broken.png"
    panel().save(good)
    before = good.read_bytes()
    broken.write_bytes(b"not an image")
    (tmp_path / "empty").mkdir()
    out = str(tmp_path / "out.png")
    cases = [
        ([str(tmp_path / "none.png"), "--out", out], "input not found"),
        ([str(tmp_path / "empty"), "--out", out], "no images"),
        ([str(broken), "--out", out], "read image"),
        ([str(good), "--out", str(good)], "is an input image"),
        ([str(good), "--out", str(tmp_path / "out.unknown")], "write image"),
        ([str(good), "--out", out, "--cell", "1"], "cell must be"),
    ]
    for argv, message in cases:
        assert main(["--in", *argv]) == 1
        assert message in capsys.readouterr().err
    assert good.read_bytes() == before
    assert not Path(out).exists()

import json
import subprocess
import sys
from collections.abc import Callable
from pathlib import Path
from typing import Any

import pytest
from PIL import Image, ImageDraw, ImageFilter

from rm2v_ml.ref_crop import Crop, RefCropError, crop_references, find_crops, main

SKIN = (250, 222, 200)
HAIR = (70, 60, 120)
CLOTHES = (60, 70, 100)
BACKDROP = (205, 220, 235)

Center = tuple[int, int]


def draw_figure(
    image: Image.Image,
    center: Center,
    width: int,
    *,
    hair: tuple[int, int, int] = HAIR,
    eyes_open: bool = True,
) -> None:
    """An anime-like bust; center and width describe the visible face."""
    draw = ImageDraw.Draw(image)
    cx, cy = center

    def ellipse(x: float, y: float, rx: float, ry: float, fill: tuple[int, int, int]) -> None:
        box = (cx + (x - rx) * width, cy + (y - ry) * width)
        draw.ellipse((*box, cx + (x + rx) * width, cy + (y + ry) * width), fill=fill)

    ellipse(0, -0.15, 0.75, 0.8, hair)
    draw.rectangle((cx - 0.15 * width, cy, cx + 0.15 * width, cy + 0.9 * width), fill=SKIN)
    ellipse(0, 1.9, 1.1, 1.15, CLOTHES)
    ellipse(0, 0, 0.5, 0.58, SKIN)
    draw.pieslice(
        (cx - 0.55 * width, cy - 0.75 * width, cx + 0.55 * width, cy + 0.25 * width),
        180,
        360,
        fill=hair,
    )
    for side in (-0.24, 0.24):
        if eyes_open:
            ellipse(side, -0.06, 0.09, 0.12, (40, 30, 60))
        else:  # a lowered lash line
            lash = (cx + (side - 0.1) * width, cy - 0.12 * width)
            lash = (*lash, cx + (side + 0.1) * width, cy)
            draw.arc(lash, 0, 180, fill=(40, 30, 60), width=max(2, width // 25))
    mouth = (cx - 0.06 * width, cy + 0.36 * width, cx + 0.06 * width, cy + 0.36 * width)
    draw.line(mouth, fill=(170, 80, 80), width=max(1, width // 40))


def gradient(size: tuple[int, int]) -> Image.Image:
    ramp = Image.linear_gradient("L").resize(size)
    return Image.composite(
        Image.new("RGB", size, BACKDROP), Image.new("RGB", size, (150, 180, 215)), ramp
    )


def portrait() -> Image.Image:
    image = Image.new("RGB", (600, 900), BACKDROP)
    draw_figure(image, (300, 300), 130)
    return image


SPREAD_FACES: list[Center] = [(220, 230), (650, 260), (1080, 220)]


def spread(count: int = 3) -> Image.Image:
    image = gradient((430 * count, 760))
    hairs = [HAIR, (150, 60, 60), (60, 110, 80)]
    for center, hair in zip(SPREAD_FACES[:count], hairs, strict=False):
        draw_figure(image, center, 120, hair=hair)
    return image


def assert_inside(crop: Crop, image: Image.Image) -> None:
    assert crop.side >= 1
    assert crop.x >= 0 and crop.x + crop.side <= image.width
    assert crop.y >= 0 and crop.y + crop.side <= image.height


def assert_frames(crop: Crop, face: Center) -> None:
    """The face is in the middle horizontally and above the middle vertically."""
    assert crop.method == "face"
    assert 0.35 < (face[0] - crop.x) / crop.side < 0.65
    assert 0.25 < (face[1] - crop.y) / crop.side < 0.52


def load_manifest(path: Path) -> dict[str, Any]:
    document = json.loads(path.read_text(encoding="utf-8"))
    assert isinstance(document, dict)
    return document


@pytest.mark.parametrize("mode", ["RGB", "L", "P", "RGBA"])
def test_portrait_gives_one_bust_crop(mode: str) -> None:
    image = portrait().convert(mode).convert("RGB")
    crops = find_crops(image)
    assert len(crops) == 1
    assert_inside(crops[0], image)
    assert_frames(crops[0], (300, 300))
    # Hair and shoulders fit, the whole figure does not.
    assert 2.2 * 130 < crops[0].side < 5 * 130


@pytest.mark.parametrize("mode", ["RGB", "L"])
def test_closed_eyes_are_found(mode: str) -> None:
    image = Image.new("RGB", (600, 900), BACKDROP)
    draw_figure(image, (300, 300), 130, eyes_open=False)
    crops = find_crops(image.convert(mode).convert("RGB"))
    assert len(crops) == 1
    assert_frames(crops[0], (300, 300))


@pytest.mark.parametrize("angle", [-35, 35])
def test_tilted_head_is_found(angle: int) -> None:
    image = Image.new("RGB", (700, 700), BACKDROP)
    draw_figure(image, (350, 350), 130)
    crops = find_crops(image.rotate(angle, Image.Resampling.BICUBIC, fillcolor=BACKDROP))
    assert len(crops) == 1
    assert_frames(crops[0], (350, 350))


def draw_profile(image: Image.Image, center: Center, width: int) -> None:
    """A head looking right: one eye, hair above and behind the face."""
    draw = ImageDraw.Draw(image)
    cx, cy = center
    draw.ellipse(
        (cx - 1.5 * width, cy - 1.4 * width, cx + 0.6 * width, cy + 1.0 * width), fill=HAIR
    )
    draw.rectangle((cx - 1.1 * width, cy + 0.9 * width, cx + 0.4 * width, cy + 3 * width), CLOTHES)
    face = [
        (-0.5, -0.5),
        (0.45, -0.5),
        (0.45, 0),
        (0.62, 0.2),
        (0.45, 0.3),
        (0.4, 0.7),
        (-0.4, 0.5),
    ]
    draw.polygon([(cx + x * width, cy + y * width) for x, y in face], fill=SKIN)
    eye = (cx + 0.1 * width, cy - 0.25 * width, cx + 0.3 * width, cy + 0.05 * width)
    draw.ellipse(eye, fill=(40, 30, 60))


def test_profile_in_color_is_found() -> None:
    image = Image.new("RGB", (600, 900), BACKDROP)
    draw_profile(image, (300, 280), 120)
    crops = find_crops(image)
    assert len(crops) == 1
    assert_frames(crops[0], (300, 290))


def draw_back_of_head(image: Image.Image) -> None:
    """Hair with dark strands ending in tips over a bare neck."""
    draw = ImageDraw.Draw(image)
    draw.rectangle((240, 300, 360, 470), fill=SKIN)
    draw.ellipse((100, 440, 500, 1100), fill=CLOTHES)
    draw.ellipse((170, 120, 430, 390), fill=HAIR)
    for x in range(190, 420, 30):
        draw.polygon([(x - 18, 340), (x + 18, 340), (x, 415)], fill=HAIR)
        draw.line((x, 180, x + 4, 400), fill=(25, 20, 40), width=4)


def draw_hand(image: Image.Image) -> None:
    """A palm and four fingers: skin crossed by long parallel lines."""
    draw = ImageDraw.Draw(image)
    draw.rectangle((230, 560, 390, 900), fill=CLOTHES)
    draw.rounded_rectangle((200, 330, 420, 580), 40, fill=SKIN)
    for i in range(4):
        box = (205 + 54 * i, 150, 253 + 54 * i, 400)
        draw.rounded_rectangle(box, 22, fill=SKIN, outline=(30, 20, 30), width=4)
    draw.line((215, 440, 400, 425), fill=(30, 20, 30), width=4)


def draw_suit(image: Image.Image) -> None:
    """A headless jacket: a light shirt between dark lapels, with buttons."""
    draw = ImageDraw.Draw(image)
    draw.rectangle((100, 100, 500, 900), fill=CLOTHES)
    draw.polygon([(210, 100), (390, 100), (300, 560)], fill=(245, 245, 245))
    draw.polygon([(270, 130), (330, 130), (300, 170)], fill=(30, 20, 40))
    for y in (240, 320, 400):
        draw.ellipse((293, y, 307, y + 14), fill=(30, 20, 40))


def draw_lettering(image: Image.Image) -> None:
    draw = ImageDraw.Draw(image)
    draw.rectangle((60, 200, 540, 420), fill="white")
    for x in range(80, 520, 44):
        draw.ellipse((x, 240, x + 30, 280), outline="black", width=8)
        draw.rectangle((x, 330, x + 8, 380), fill="black")
        draw.rectangle((x, 350, x + 28, 358), fill="black")


@pytest.mark.parametrize("mode", ["RGB", "L"])
@pytest.mark.parametrize("draw", [draw_back_of_head, draw_hand, draw_suit, draw_lettering])
def test_lookalikes_are_not_faces(draw: Callable[[Image.Image], None], mode: str) -> None:
    image = Image.new("RGB", (600, 900), BACKDROP)
    draw(image)
    (crop,) = find_crops(image.convert(mode).convert("RGB"))
    assert (crop.method, crop.score) == ("fallback", 0.0)


def test_blurred_face_is_not_a_reference() -> None:
    image = portrait().filter(ImageFilter.GaussianBlur(14))
    (crop,) = find_crops(image)
    assert crop.method == "fallback"


def test_only_the_face_is_cropped_next_to_a_hand() -> None:
    image = Image.new("RGB", (1200, 900), BACKDROP)
    draw_hand(image)
    draw_figure(image, (850, 300), 130)
    crops = find_crops(image)
    assert len(crops) == 1
    assert_frames(crops[0], (850, 300))


@pytest.mark.parametrize("bun", [0, 90])
def test_crop_includes_the_top_of_the_hair(bun: int) -> None:
    image = Image.new("RGB", (900, 1200), BACKDROP)
    width, (cx, cy) = 150, (450, 480)
    draw = ImageDraw.Draw(image)
    top = round(cy - 0.95 * width) - bun
    draw.ellipse((cx - 70, top, cx + 70, cy), fill=HAIR)
    draw_figure(image, (cx, cy), width)
    (crop,) = find_crops(image)
    assert_frames(crop, (cx, cy))
    assert crop.y <= top + 0.01 * crop.side
    assert crop.y + crop.side > cy + 1.2 * width  # the collar


def test_neighbor_face_is_kept_out_of_the_crop() -> None:
    image = Image.new("RGB", (900, 700), BACKDROP)
    faces = [(290, 280), (560, 280)]
    for center in faces:
        draw_figure(image, center, 130)
    crops = find_crops(image)
    assert len(crops) == 2
    left, right = crops
    assert left.x < faces[0][0] < left.x + left.side <= faces[1][0]
    assert faces[0][0] <= right.x < faces[1][0] < right.x + right.side


@pytest.mark.parametrize("mode", ["RGB", "L"])
@pytest.mark.parametrize("count", [2, 3])
def test_spread_gives_one_crop_per_character(mode: str, count: int) -> None:
    image = spread(count).convert(mode).convert("RGB")
    crops = find_crops(image)
    assert len(crops) == count
    for crop, face in zip(crops, SPREAD_FACES, strict=False):  # left to right
        assert_inside(crop, image)
        assert_frames(crop, face)
    for left, right in zip(crops, crops[1:], strict=False):
        overlap = max(0, left.x + left.side - right.x)
        assert overlap < 0.35 * min(left.side, right.side)


def test_max_crops_limits_the_result() -> None:
    crops = find_crops(spread(), max_crops=2)
    assert len(crops) == 2
    assert crops[0].x < crops[1].x


@pytest.mark.parametrize("face", [(70, 110), (530, 110)])
def test_crop_is_shifted_inside_the_image(face: Center) -> None:
    image = Image.new("RGB", (600, 900), BACKDROP)
    draw_figure(image, face, 120)
    crops = find_crops(image)
    assert len(crops) == 1
    crop = crops[0]
    assert crop.method == "face"
    assert_inside(crop, image)
    assert crop.y == 0
    assert crop.x == (0 if face[0] < 300 else image.width - crop.side)
    assert crop.x < face[0] < crop.x + crop.side


def test_crop_shrinks_to_a_small_image() -> None:
    image = Image.new("RGB", (300, 260), BACKDROP)
    draw_figure(image, (150, 120), 110)
    (crop,) = find_crops(image)
    assert (crop.method, crop.side, crop.y) == ("face", 260, 0)


@pytest.mark.parametrize("color", ["white", "black", "gray", SKIN])
def test_flat_image_falls_back_to_upper_center(color: str | tuple[int, int, int]) -> None:
    image = Image.new("RGB", (400, 800), color)
    (crop,) = find_crops(image)
    assert_inside(crop, image)
    assert (crop.method, crop.score, crop.y) == ("fallback", 0.0, 0)
    assert abs(crop.x + crop.side / 2 - 200) < 20


def test_fallback_prefers_detail() -> None:
    image = Image.new("RGB", (900, 300), "white")
    draw = ImageDraw.Draw(image)
    for x in range(660, 880, 12):
        draw.line((x, 20, x, 200), fill="black", width=2)
    (crop,) = find_crops(image, min_score=1)
    assert crop.method == "fallback"
    assert crop.x + crop.side > 860


@pytest.mark.parametrize("size", [(1, 1), (3, 2), (1, 500), (500, 1), (17, 23)])
def test_tiny_images(size: tuple[int, int]) -> None:
    image = Image.new("RGB", size, BACKDROP)
    (crop,) = find_crops(image)
    assert_inside(crop, image)
    assert crop.method == "fallback"


@pytest.mark.parametrize(
    "options", [{"max_crops": 0}, {"max_crops": 101}, {"min_score": -0.1}, {"min_score": 1.1}]
)
def test_bad_parameters(options: dict[str, Any]) -> None:
    with pytest.raises(RefCropError):
        find_crops(Image.new("RGB", (8, 8)), **options)


def test_output_is_deterministic(tmp_path: Path) -> None:
    spread().save(tmp_path / "spread.png")
    runs = []
    for name in ("a", "b"):
        written = crop_references([tmp_path / "spread.png"], tmp_path / name, size=96)
        runs.append({path.name: path.read_bytes() for path in written})
    assert runs[0] == runs[1]
    assert len(runs[0]) == 4


def test_cli_writes_crops_and_manifest(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    source, out = tmp_path / "in", tmp_path / "out"
    source.mkdir()
    spread(2).save(source / "b.png")
    portrait().convert("L").save(source / "a.jpg")
    (source / "notes.txt").write_text("not an image", encoding="utf-8")
    portrait().save(source / "old.crop-00.png")  # earlier output is not an input

    assert main([str(source), "--out", str(out), "--size", "128", "--max-crops", "3"]) == 0

    document = load_manifest(out / "manifest.json")
    assert document["tool"] == "rm2v-refcrop"
    assert document["version"] == 1
    assert document["size"] == 128
    assert document["max_crops"] == 3
    assert [Path(s["source"]).name for s in document["sources"]] == ["a.jpg", "b.png"]
    assert [len(s["crops"]) for s in document["sources"]] == [1, 2]
    files = []
    for entry in document["sources"]:
        for index, crop in enumerate(entry["crops"]):
            assert crop["index"] == index
            assert crop["file"] == f"{Path(entry['source']).stem}.crop-{index:02d}.png"
            assert crop["w"] == crop["h"] > 0
            assert 0 <= crop["x"] <= entry["width"] - crop["w"]
            assert 0 <= crop["y"] <= entry["height"] - crop["h"]
            assert 0 < crop["score"] <= 1
            assert crop["method"] == "face"
            with Image.open(out / crop["file"]) as image:
                assert (image.format, image.mode, image.size) == ("PNG", "RGB", (128, 128))
            files.append(crop["file"])
    printed = [Path(line).name for line in capsys.readouterr().out.splitlines()]
    assert printed == [*files, "manifest.json"]


def test_exif_orientation_defines_the_coordinates(tmp_path: Path) -> None:
    exif = Image.Exif()
    exif[0x0112] = 6  # shown rotated by 90 degrees clockwise
    turned = portrait().transpose(Image.Transpose.ROTATE_90)
    turned.save(tmp_path / "photo.png", exif=exif)
    crop_references([tmp_path / "photo.png"], tmp_path / "out", size=64)
    (entry,) = load_manifest(tmp_path / "out" / "manifest.json")["sources"]
    assert (entry["width"], entry["height"]) == (600, 900)
    (record,) = entry["crops"]
    crop = Crop(record["x"], record["y"], record["w"], record["score"], record["method"])
    assert_frames(crop, (300, 300))


def test_transparency_becomes_white(tmp_path: Path) -> None:
    Image.new("RGBA", (40, 40), (0, 0, 0, 0)).save(tmp_path / "clear.png")
    crop_references([tmp_path / "clear.png"], tmp_path / "out", size=16)
    with Image.open(tmp_path / "out" / "clear.crop-00.png") as image:
        assert image.getpixel((8, 8)) == (255, 255, 255)


def test_same_stems_do_not_collide(tmp_path: Path) -> None:
    for name in ("01.bmp", "01.png"):
        Image.new("RGB", (20, 20)).save(tmp_path / name)
    # A repeated file is cropped once.
    inputs = [tmp_path, tmp_path / "01.png"]
    written = crop_references(inputs, tmp_path / "out", size=16)
    names = [path.name for path in written]
    assert names == ["01.crop-00.png", "01-2.crop-00.png", "manifest.json"]


def test_custom_manifest_path(tmp_path: Path) -> None:
    Image.new("RGB", (20, 20)).save(tmp_path / "a.png")
    manifest = tmp_path / "meta" / "refs.json"
    args = [str(tmp_path / "a.png"), "--out", str(tmp_path / "out"), "--manifest", str(manifest)]
    assert main(args) == 0
    assert load_manifest(manifest)["sources"][0]["crops"][0]["method"] == "fallback"
    assert not (tmp_path / "out" / "manifest.json").exists()


def test_cli_reports_bad_input(tmp_path: Path, capsys: pytest.CaptureFixture[str]) -> None:
    good = tmp_path / "good.png"
    Image.new("RGB", (20, 20)).save(good)
    broken = tmp_path / "broken.png"
    broken.write_bytes(b"not a png")
    empty = tmp_path / "empty"
    empty.mkdir()
    own = tmp_path / "x.png"
    own.write_bytes(good.read_bytes())
    clash = tmp_path / "x.crop-00.png"
    clash.write_bytes(good.read_bytes())
    out = str(tmp_path / "out")
    cases = [
        ([str(tmp_path / "missing.png"), "--out", out], "input not found"),
        ([str(broken), "--out", out], "read image"),
        ([str(empty), "--out", out], "no images in"),
        ([str(good), "--out", out, "--size", "0"], "size must be"),
        ([str(good), "--out", str(good)], "write image"),
        ([str(own), str(clash), "--out", str(tmp_path)], "is an input image"),
    ]
    for args, message in cases:
        assert main(args) == 1, args
        captured = capsys.readouterr()
        assert captured.err.startswith("error: ")
        assert message in captured.err
        assert captured.out == ""
    assert clash.read_bytes() == good.read_bytes()


def test_runs_as_a_module(tmp_path: Path) -> None:
    result = subprocess.run(
        [sys.executable, "-m", "rm2v_ml.ref_crop", "missing.png", "--out", str(tmp_path)],
        capture_output=True,
        text=True,
        cwd=Path(__file__).parents[1],
        check=False,
    )
    assert result.returncode == 1
    assert "input not found" in result.stderr

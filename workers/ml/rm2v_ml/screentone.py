"""Turns generated color panels into uniform black-and-white manga art.

bw_screentone keeps line art solid black and light areas pure white, and
replaces mid-tones with a regular dot pattern whose dots grow with darkness.
The output has only black and white pixels, so a color cast cannot survive.
color only normalizes the image: EXIF orientation, RGB, alpha on white.

CPU only, no network, no randomness: the same input gives the same bytes.

Run: python -m rm2v_ml.screentone --in panel.png --out panel-bw.png
"""

from __future__ import annotations

import argparse
import sys
from pathlib import Path

from PIL import Image, ImageChops, ImageFilter, ImageOps

MODE_BW = "bw_screentone"
MODE_COLOR = "color"
MODES = (MODE_BW, MODE_COLOR)

DEFAULT_CELL = 8
MIN_CELL, MAX_CELL = 4, 64
DEFAULT_BLACK = 60
DEFAULT_WHITE = 225

# A stroke narrower than LINE_WINDOW pixels and darker than its surroundings
# by LINE_CONTRAST is line art even if it is gray: dots would break it up.
LINE_WINDOW = 5
LINE_CONTRAST = 64

IMAGE_SUFFIXES = frozenset({".png", ".jpg", ".jpeg", ".webp", ".bmp", ".tif", ".tiff"})


class ScreentoneError(ValueError):
    """The filter cannot run: bad parameter or unusable file."""


def _check_params(mode: str, cell: int, black: int, white: int) -> None:
    if mode not in MODES:
        raise ScreentoneError(f"unknown mode {mode!r}, expected one of: {', '.join(MODES)}")
    if not MIN_CELL <= cell <= MAX_CELL:
        raise ScreentoneError(f"cell must be from {MIN_CELL} to {MAX_CELL}, got {cell}")
    if not 0 <= black < white <= 255:
        raise ScreentoneError(
            f"levels must satisfy 0 <= black < white <= 255, got black={black}, white={white}"
        )


def _normalize(image: Image.Image) -> Image.Image:
    """Apply EXIF orientation and flatten any image mode to RGB on white."""
    image = ImageOps.exif_transpose(image)
    if image.mode.startswith("I"):
        # 16-bit grayscale: a plain convert() clips it to white.
        image = image.convert("I").point(lambda value: value * (1 / 256)).convert("L")
    rgba = image.convert("RGBA")
    flat = Image.new("RGBA", rgba.size, (255, 255, 255, 255))
    flat.alpha_composite(rgba)
    return flat.convert("RGB")


def _threshold_tile(cell: int, black: int, white: int) -> list[bytes]:
    """Rows of a cell x cell tile; a pixel is inked where the tone is below it.

    Two dots per tile, at the corner and at the center, give the classic 45
    degree screen. Pixels are ranked by distance to the nearest dot, so the
    inked share of the tile grows evenly with darkness.
    """
    period = 2 * cell  # coordinates are doubled to keep pixel centers integer

    def distance(x: int, y: int) -> int:
        def squared(center: int) -> int:
            dx, dy = abs(2 * x + 1 - center), abs(2 * y + 1 - center)
            return min(dx, period - dx) ** 2 + min(dy, period - dy) ** 2

        return min(squared(0), squared(cell))

    pixels = [(x, y) for y in range(cell) for x in range(cell)]
    pixels.sort(key=lambda p: (distance(*p), p[1], p[0]))
    rows = [bytearray(cell) for _ in range(cell)]
    for rank, (x, y) in enumerate(pixels):
        rows[y][x] = white - round((white - black) * (rank + 0.5) / len(pixels))
    return [bytes(row) for row in rows]


def _threshold_map(size: tuple[int, int], cell: int, black: int, white: int) -> Image.Image:
    width, height = size
    rows = [(row * (width // cell + 1))[:width] for row in _threshold_tile(cell, black, white)]
    return Image.frombytes("L", size, b"".join(rows[y % cell] for y in range(height)))


def _line_art(gray: Image.Image, black: int) -> Image.Image:
    """Mask (255 = ink) of solid blacks and of thin strokes darker than their surroundings."""
    solid = gray.point([255 if value <= black else 0 for value in range(256)])
    # Morphological closing erases thin dark strokes but keeps the edges of
    # larger areas, so tone borders do not get a false outline.
    closed = gray.filter(ImageFilter.MaxFilter(LINE_WINDOW)).filter(
        ImageFilter.MinFilter(LINE_WINDOW)
    )
    strokes = ImageChops.subtract(closed, gray).point(
        [255 if value >= LINE_CONTRAST else 0 for value in range(256)]
    )
    return ImageChops.lighter(solid, strokes)


def apply_screentone(
    image: Image.Image,
    mode: str = MODE_BW,
    *,
    cell: int = DEFAULT_CELL,
    black: int = DEFAULT_BLACK,
    white: int = DEFAULT_WHITE,
) -> Image.Image:
    """Return a new RGB image of the same size (after EXIF rotation).

    cell is the period of the dot pattern in pixels. Tones up to black become
    solid black, tones from white up become pure white. All three only matter
    in bw_screentone mode, but are always validated.
    """
    _check_params(mode, cell, black, white)
    rgb = _normalize(image)
    if mode == MODE_COLOR:
        return rgb
    gray = rgb.convert("L")
    dots = ImageChops.subtract(_threshold_map(gray.size, cell, black, white), gray).point(
        [0] + [255] * 255
    )
    # Light tones stay white even inside a stroke's soft edge.
    paper = gray.point([255 if value >= white else 0 for value in range(256)])
    ink = ImageChops.subtract(ImageChops.lighter(dots, _line_art(gray, black)), paper)
    result = ImageChops.invert(ink)
    return Image.merge("RGB", (result, result, result))


def _jobs(source: Path, target: Path) -> list[tuple[Path, Path]]:
    """Pairs of input and output files. A folder maps to PNG files in a folder."""
    if source.is_file():
        jobs = [(source, target)]
    elif source.is_dir():
        files = sorted(
            p for p in source.iterdir() if p.is_file() and p.suffix.lower() in IMAGE_SUFFIXES
        )
        if not files:
            raise ScreentoneError(f"no images in {source}")
        jobs = [(path, target / f"{path.stem}.png") for path in files]
        seen: dict[str, Path] = {}
        for path, out in jobs:
            other = seen.setdefault(out.name.lower(), path)
            if other != path:
                raise ScreentoneError(f"{other.name} and {path.name} would both become {out.name}")
    else:
        raise ScreentoneError(f"input not found: {source}")

    inputs = {path.resolve() for path, _ in jobs}
    for _, out in jobs:
        if out.resolve() in inputs:
            raise ScreentoneError(f"{out} is an input image, choose another --out")
    return jobs


def _convert_file(
    source: Path, target: Path, mode: str, *, cell: int, black: int, white: int
) -> None:
    try:
        with Image.open(source) as image:
            result = apply_screentone(image, mode, cell=cell, black=black, white=white)
    except (OSError, SyntaxError, Image.DecompressionBombError) as e:
        raise ScreentoneError(f"read image {source}: {e}") from e
    try:
        target.parent.mkdir(parents=True, exist_ok=True)
        result.save(target)
    except (OSError, ValueError) as e:  # ValueError: unknown file extension
        raise ScreentoneError(f"write image {target}: {e}") from e


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").partition("\n")[0])
    parser.add_argument(
        "--in", dest="source", type=Path, required=True, help="image, or a folder of images"
    )
    parser.add_argument(
        "--out", type=Path, required=True, help="output image, or a folder if --in is a folder"
    )
    parser.add_argument("--mode", choices=MODES, default=MODE_BW)
    parser.add_argument("--cell", type=int, default=DEFAULT_CELL, help="dot pattern period, px")
    parser.add_argument(
        "--black", type=int, default=DEFAULT_BLACK, help="tones up to this are solid black"
    )
    parser.add_argument(
        "--white", type=int, default=DEFAULT_WHITE, help="tones from this up are pure white"
    )
    args = parser.parse_args(argv)
    try:
        _check_params(args.mode, args.cell, args.black, args.white)
        for source, target in _jobs(args.source, args.out):
            _convert_file(
                source, target, args.mode, cell=args.cell, black=args.black, white=args.white
            )
            print(target)
    except ScreentoneError as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())

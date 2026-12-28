"""Cuts square character portraits out of illustrations for IP-Adapter references.

Every head found becomes one bust crop: hair, face, collar and shoulders. The
search runs on small copies of the image:

- dark spots with clean skin under them are paired as eyes, at any head tilt.
  Both must have a near-black lash line and mirror each other;
- in the frame of the two eyes there must be smooth skin, a short mouth, hair
  around and a closed outline below. That rejects the back of a head, hands,
  folds and lettering, and needs no color, so it also works on B&W art;
- in color pictures a compact skin patch with one eye under hair is a face
  too: a profile or lowered eyes.

A head counts only if two of three resamplings of the image agree on it. Its
crop is sized by the face and the hair, and avoids the faces next to it.

If no head is convincing, the most detailed square in the upper part of the
image is returned and marked as "fallback".

Heuristics, not a trained model: check the crops before using them. CPU only,
no network, no randomness: the same input gives the same bytes.

Run: python -m rm2v_ml.ref_crop illustrations/ --out refs/
"""

from __future__ import annotations

import argparse
import json
import math
import re
import sys
from collections.abc import Sequence
from dataclasses import dataclass, replace
from pathlib import Path
from typing import Any, Literal

from PIL import Image, ImageChops, ImageFilter, ImageOps

TOOL = "rm2v-refcrop"
MANIFEST_VERSION = 1

DEFAULT_SIZE = 512
MIN_SIZE, MAX_SIZE = 16, 4096
DEFAULT_MAX_CROPS = 4
MAX_CROPS_LIMIT = 100  # crop numbers in file names have two digits
DEFAULT_MIN_SCORE = 0.55

IMAGE_SUFFIXES = frozenset({".png", ".jpg", ".jpeg", ".webp", ".bmp"})
# Our own output: skipped in folders, so a second run does not crop the crops.
_CROP_NAME = re.compile(r"\.crop-\d{2}\.png$", re.IGNORECASE)

# Longest side of the copy used for the search.
WORK_SIDE = 384

# The search runs on three resamplings: longest side and whether it is mirrored.
# Lashes, mouth and outlines are checked on a copy twice as large.
VIEWS = ((WORK_SIDE, False), (360, True), (408, False))
VIEW_SCORE = 0.3  # least score of a face in one view, so a lower --min-score adds nothing

# Face geometry. The width is the skin from cheek to cheek; the frame of a
# candidate has its origin between the eyes and the eye distance as the unit.
CROP_SIDE = 3.9  # least side of the crop in face widths: hair, collar and shoulders
MAX_CROWN = 2.2  # face center to the top of the hair, in face widths
HAIR_MARGIN = 1.04
FACE_LEVEL = 0.40  # height of the face center in the crop, from the top
MAX_FACE_LEVEL = 0.48  # the same when the crop is too small for tall hair
FACE_BELOW_EYES = 0.3  # face center below the eye line, in eye distances
MIN_EYE_PX, MAX_EYE_PX = 6.0, 34.0
MIN_EYE_DISTANCE = 11.0  # closer eyes have no readable detail in the working copy
MAX_EYE_DISTANCE = 0.42  # of the short side
MAX_EYE_SLOPE = 1.15  # heads tilt by up to about 49 degrees
MAX_LASH = 100  # anything lighter is a hair strand or a fold, not a lash line
MAX_MOUTH = 0.9  # in eye distances; a longer dark line is a fold or an outline
MAX_LASH_LINE = 1.4  # the same for lashes, which may touch a strand of hair
MIN_EDGE = 40  # luminance step at a lash; a blurred background is softer
GRAY_TONE = 0.85  # stands for the skin tone when there is no color
MIN_PATCH_PX = 80  # smallest skin patch that can be a face
MIN_RELATIVE_WIDTH = 0.5  # of the best face in the picture

Method = Literal["face", "fallback"]


class RefCropError(ValueError):
    """The cropper cannot run: bad parameter or unusable file."""


@dataclass(frozen=True)
class Crop:
    """A square in source pixels, after EXIF orientation is applied."""

    x: int
    y: int
    side: int
    score: float
    method: Method


@dataclass(frozen=True)
class _Face:
    """A face candidate in working-copy pixels."""

    cx: float
    cy: float
    width: float
    score: float
    crown: float = 0.0  # from the face center to the top of the hair


@dataclass(frozen=True)
class _Eye:
    """A dark spot with clean lighter skin under it, in working-copy pixels."""

    x: int
    y: int
    size: float
    score: float


class _Integral:
    """Summed-area table: the mean of any box in constant time."""

    def __init__(self, values: Sequence[int], width: int, height: int) -> None:
        self.width, self.height = width, height
        self._rows = [[0] * (width + 1)]
        for y in range(height):
            above = self._rows[-1]
            row = [0]
            total = 0
            for x, value in enumerate(values[y * width : (y + 1) * width], start=1):
                total += value
                row.append(above[x] + total)
            self._rows.append(row)

    def mean(self, left: float, top: float, right: float, bottom: float) -> float:
        """Mean over the box clamped to the image; a box fully outside takes the edge pixel."""
        # The hot spot of the search: plain comparisons are twice as fast as min and max.
        x0, y0, x1, y1 = int(left + 0.5), int(top + 0.5), int(right + 0.5), int(bottom + 0.5)
        if x0 < 0:
            x0 = 0
        elif x0 >= self.width:
            x0 = self.width - 1
        if y0 < 0:
            y0 = 0
        elif y0 >= self.height:
            y0 = self.height - 1
        if x1 <= x0:
            x1 = x0 + 1
        elif x1 > self.width:
            x1 = self.width
        if y1 <= y0:
            y1 = y0 + 1
        elif y1 > self.height:
            y1 = self.height
        upper, lower = self._rows[y0], self._rows[y1]
        return (lower[x1] - lower[x0] - upper[x1] + upper[x0]) / ((x1 - x0) * (y1 - y0))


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


def _is_skin(r: int, g: int, b: int) -> bool:
    """Warm, bright, pinkish and not saturated. Rejects paper, red clothes and blond hair."""
    return (
        r >= 150
        and g >= 105
        and 14 <= r - b <= 95
        and 5 <= r - g <= 75
        and g >= b - 12
        and r - g >= 0.42 * (r - b)
    )


def _skin_mask(rgb: Image.Image) -> list[int] | None:
    """1 for skin-like pixels, or None if color says nothing about skin."""
    data = rgb.tobytes()
    pixels = list(zip(data[0::3], data[1::3], data[2::3], strict=True))
    colored = sum(max(p) - min(p) > 24 for p in pixels)
    if colored < 0.03 * len(pixels):
        return None
    mask = [int(_is_skin(*p)) for p in pixels]
    # Sepia scans and sunset scenes are skin-colored everywhere.
    return mask if 0 < sum(mask) < 0.6 * len(mask) else None


def _shrink(image: Image.Image, side: int) -> Image.Image:
    ratio = min(1.0, side / max(image.size))
    size = (max(1, round(image.width * ratio)), max(1, round(image.height * ratio)))
    return image.resize(size, Image.Resampling.BOX)


def _clamp(value: float, low: float, high: float) -> float:
    """Position of the value between low and high, 0..1."""
    return min(1.0, max(0.0, (value - low) / (high - low)))


class _Maps:
    """Lookup tables of the working copy and of the finer copy."""

    def __init__(self, work: Image.Image, fine: Image.Image) -> None:
        self.width, self.height = work.size
        self.scale = fine.width / work.width
        # Stretch the contrast: pale prints and dark scenes get the same thresholds.
        self.gray = ImageOps.autocontrast(work.convert("L"), cutoff=1)
        lum = self.gray.tobytes()
        self.lum = _Integral(lum, *work.size)
        self.lum2 = _Integral([v * v for v in lum], *work.size)
        self.mask = _skin_mask(work)
        self.skin = _Integral(self.mask, *work.size) if self.mask else None
        self.fine_width, self.fine_height = fine.size
        self.fine = ImageOps.autocontrast(fine.convert("L"), cutoff=1).tobytes()
        self.fine_lum = _Integral(self.fine, *fine.size)

    def deviation(self, left: float, top: float, right: float, bottom: float) -> float:
        mean = self.lum.mean(left, top, right, bottom)
        return math.sqrt(max(0.0, self.lum2.mean(left, top, right, bottom) - mean * mean))

    def pixel(self, x: float, y: float) -> int | None:
        """Luminance of the finer copy at working-copy coordinates."""
        column, row = int(x * self.scale), int(y * self.scale)
        if 0 <= column < self.fine_width and 0 <= row < self.fine_height:
            return self.fine[row * self.fine_width + column]
        return None


class _Frame:
    """Face coordinates: u runs from the left eye to the right one, v to the chin."""

    def __init__(self, maps: _Maps, left: _Eye, right: _Eye) -> None:
        self.maps = maps
        dx, dy = right.x - left.x, right.y - left.y
        self.unit = math.hypot(dx, dy)
        self.dx, self.dy = dx, dy
        self.x, self.y = (left.x + right.x) / 2, (left.y + right.y) / 2

    def point(self, u: float, v: float) -> tuple[float, float]:
        return self.x + u * self.dx - v * self.dy, self.y + u * self.dy + v * self.dx

    def light(self, u: float, v: float, half: float) -> float:
        """Mean luminance of a small square around the point."""
        x, y = self.point(u, v)
        scale = self.maps.scale
        half *= self.unit * scale
        x, y = x * scale, y * scale
        return self.maps.fine_lum.mean(x - half, y - half, x + half, y + half)

    def tone(self, u: float, v: float, half: float) -> float:
        """Share of skin-toned pixels in a small square; only with a skin map."""
        x, y = self.point(u, v)
        half *= self.unit
        assert self.maps.skin
        return self.maps.skin.mean(x - half, y - half, x + half, y + half)

    def pixel(self, u: float, v: float) -> int | None:
        return self.maps.pixel(*self.point(u, v))


def _lash(maps: _Maps, x: int, y: int, reach: float) -> float:
    """Darkness of the darkest tenth of the spot. Lash lines are nearly black, hair is not."""
    offsets = [i * reach / 4 for i in range(-4, 5)]
    values = sorted(
        value
        for dx in offsets
        for dy in offsets
        if (value := maps.pixel(x + dx, y + dy)) is not None
    )
    return sum(values[:8]) / 8 if len(values) >= 8 else 255.0


# Darkness an eye shows around its center: an oval spot in clean skin.
_EYE_GRID = tuple((i / 4, j / 4) for j in range(-3, 5) for i in range(-4, 5))
_EYE_SHAPE = tuple(1.0 if (a / 0.75) ** 2 + (b / 0.6) ** 2 < 1 else 0.0 for a, b in _EYE_GRID)


def _correlation(first: Sequence[float], second: Sequence[float]) -> float:
    mean_a, mean_b = sum(first) / len(first), sum(second) / len(second)
    common = sum((a - mean_a) * (b - mean_b) for a, b in zip(first, second, strict=True))
    power = sum((a - mean_a) ** 2 for a in first) * sum((b - mean_b) ** 2 for b in second)
    return common / math.sqrt(power) if power > 0 else 0.0


def _edge(maps: _Maps, x: float, y: float, reach: float) -> int:
    """The sharpest vertical step in the spot; a blurred background has none."""
    step = 1 / maps.scale
    sharpest = 0
    for i in range(-3, 4):
        previous = None
        for j in range(math.ceil(2 * reach / step) + 1):
            value = maps.pixel(x + i * reach / 3, y - reach + j * step)
            if value is not None and previous is not None:
                sharpest = max(sharpest, abs(value - previous))
            previous = value
    return sharpest


def _darker_than_below(gray: Image.Image, size: float) -> bytes:
    """Nonzero where a spot may be darker than the skin under it.

    A rough check with fast image filters and a loose limit: it only spares the
    exact one in _eyes the plain areas, which are most of the picture.
    """
    spot = gray.filter(ImageFilter.BoxBlur((0.45 * size - 0.5, 0.35 * size - 0.5)))
    under = gray.filter(ImageFilter.BoxBlur((0.4 * size - 0.5, max(0.0, 0.175 * size - 0.5))))
    under = ImageChops.offset(under, 0, -round(0.725 * size))
    return ImageChops.subtract(under, spot).point(lambda value: 255 * (value > 8)).tobytes()


def _eyes(maps: _Maps, limit: int = 200) -> list[_Eye]:
    """Spots that may be eyes, open or closed, best first."""
    lum = maps.lum
    found: list[_Eye] = []
    size = MIN_EYE_PX
    while size <= MAX_EYE_PX:
        step = max(1, round(size / 6))
        hopeful = _darker_than_below(maps.gray, size)
        for y in range(int(0.6 * size), maps.height - int(0.9 * size), step):
            for x in range(int(0.6 * size), maps.width - int(0.6 * size), step):
                if not hopeful[y * maps.width + x]:
                    continue
                spot = lum.mean(x - 0.45 * size, y - 0.35 * size, x + 0.45 * size, y + 0.35 * size)
                under = (x - 0.4 * size, y + 0.55 * size, x + 0.4 * size, y + 0.9 * size)
                cheek = lum.mean(*under)
                if cheek - spot < 25 or cheek < 110:
                    continue
                sides = [
                    lum.mean(x + a * size, y - 0.2 * size, x + b * size, y + 0.4 * size) - spot
                    for a, b in ((-0.9, -0.62), (0.62, 0.9))
                ]
                if max(sides) < 20:
                    continue
                inside = (x - 0.5 * size, y - 0.4 * size, x + 0.5 * size, y + 0.4 * size)
                score = (
                    0.4 * _clamp(cheek - spot, 0, 90)
                    + 0.25 * _clamp(max(sides), 0, 90)
                    + 0.15 * _clamp(min(sides), 0, 70)
                    + 0.2 * _clamp(maps.deviation(*inside), 0, 55)
                    - min(0.4, maps.deviation(*under) / 60)
                    # Bold eyes reach every limit above: let the best centered spot win.
                    + 0.00001 * (cheek - spot + min(sides))
                )
                if score > 0.4:
                    found.append(_Eye(x, y, size, score))
        size *= 1.25
    found.sort(key=lambda e: (-e.score, e.y, e.x, e.size))
    kept: list[_Eye] = []
    for eye in found:
        if len(kept) == limit:
            break
        if (
            all(math.hypot(eye.x - k.x, eye.y - k.y) > 0.6 * max(eye.size, k.size) for k in kept)
            and _lash(maps, eye.x, eye.y, 0.6 * eye.size) <= MAX_LASH
        ):
            kept.append(eye)
    return kept


# Points of the lower face that are plain skin on any face.
_CHEEKS = tuple(
    (u, v)
    for v in (0.3, 0.45, 0.6, 0.75)
    for u in (-0.5, -0.3, -0.1, 0.1, 0.3, 0.5)
    if abs(u) <= 0.72 - 0.35 * v
)

# What every real face shows at least a little of, open or shut eyes, any tilt.
_MINIMUM = {
    "tone": 0.5,
    "dark": 0.3,
    "bridge": 0.35,
    "neck": 0.2,
    "smooth": 0.28,
    "closed": 0.4,
    "mouth": 0.12,
    "hair": 0.2,
}
# Evidence for a face and its weight: rounded logistic regression over hand-marked
# light novel illustrations, color and B&W. The limits above were set by hand.
_WEIGHTS = {
    "level": 0.2,
    "dark": 1.2,
    "bridge": 0.3,
    "smooth": 1.0,
    "mouth": 2.1,
    "hair": 2.1,
    "beside": 1.5,
    "closed": 0.75,
    "neck": 0.8,
    "tone": 0.6,
    "high": 3.1,
}
_BIAS = -9.85


def _line_length(frame: _Frame, u: float, v: float, dark: float) -> float:
    """How far a dark line runs to both sides of the point. Lips are short, folds are long."""
    length = 0.0
    for side in (-1, 1):
        level = v
        for i in range(1, 25):
            near = [
                (value, abs(shift), level + shift)
                for shift in (-0.05, -0.025, 0.0, 0.025, 0.05)
                if (value := frame.pixel(u + side * i * 0.04, level + shift)) is not None
            ]
            if not near or min(near)[0] > dark:
                break
            level = min(near)[2]
            length += 0.04
    return length


def _is_eye_pair(frame: _Frame, left: _Eye, right: _Eye, skin: float) -> bool:
    """Both spots look like an eye and like each other, unlike folds, fingers and lettering."""
    maps, reach = frame.maps, 0.2 * frame.unit
    centers = [frame.point(side, 0) for side in (-0.5, 0.5)]
    if max(_lash(maps, x, y, reach) for x, y in centers) > MAX_LASH:
        return False
    if min(_edge(maps, x, y, reach) for x, y in centers) < MIN_EDGE:
        return False
    spots = [
        [255 - frame.light(center + side * 0.3 * a, 0.3 * b, 0.04) for a, b in _EYE_GRID]
        for center, side in ((-0.5, 1), (0.5, -1))
    ]
    shape = _clamp(min(_correlation(spot, _EYE_SHAPE) for spot in spots), 0, 0.8)
    mirror = _clamp(_correlation(*spots), 0, 0.8)
    alike = min(left.size, right.size) / max(left.size, right.size)
    if shape < 0.1 or mirror < 0.15 or shape + mirror + alike < 1.3:
        return False
    for center in (-0.5, 0.5):
        darkest, u, v = min(
            (value, center + i / 25, j / 25)
            for i in range(-5, 6)
            for j in range(-5, 6)
            if (value := frame.pixel(center + i / 25, j / 25)) is not None
        )
        if _line_length(frame, u, v, darkest + (skin - darkest) / 4) > MAX_LASH_LINE:
            return False
    return True


def _mouth(frame: _Frame, skin: float) -> float:
    """Contrast of the best short dark line with skin above, below and on both sides."""
    light = frame.light
    best = 0.0
    for i in range(-4, 5):
        for j in range(9, 25):
            u, v = i / 10, j / 20
            lips = (light(u - 0.05, v, 0.03) + light(u + 0.05, v, 0.03)) / 2
            if skin - lips <= best:
                continue
            around = min(
                light(u, v - 0.17, 0.05),
                light(u, v + 0.17, 0.05),
                light(u - 0.3, v, 0.05),
                light(u + 0.3, v, 0.05),
            )
            contrast = (around - lips) * (1 - 0.5 * abs(u))
            if contrast > best and _line_length(frame, u, v, (around + lips) / 2) < MAX_MOUTH:
                best = contrast
    return best


def _enclosure(frame: _Frame, skin: float) -> float:
    """Share of rays from the nose down and sideways that meet a jaw line, hair or neck."""
    closed = 0
    step = min(0.04, 1 / (frame.unit * frame.maps.scale))
    angles = range(-20, 201, 10)
    for degrees in angles:
        cos, sin = math.cos(math.radians(degrees)), math.sin(math.radians(degrees))
        radius = 0.75
        while radius < 1.9:
            value = frame.pixel(radius * cos, 0.35 + radius * sin)
            if value is None or abs(value - skin) > 30:
                closed += 1
                break
            radius += step
    return closed / len(angles)


def _evidence(frame: _Frame, left: _Eye, right: _Eye) -> tuple[float, dict[str, float]] | None:
    """Skin luminance and the features of _WEIGHTS, 0..1; None if this cannot be a face."""
    light = frame.light
    patches = [light(u, v, 0.07) for u, v in _CHEEKS]
    skin = sorted(patches)[int(0.7 * len(patches))]
    if skin < 120:
        return None
    flat = sum(abs(p - skin) < 22 for p in patches) / len(patches)
    neck = skin - min(light(0, j / 10, 0.06) for j in range(12, 21))
    features = {
        "level": 1 - _clamp(abs(math.degrees(math.atan2(frame.dy, frame.dx))), 0, 50),
        "dark": _clamp(skin - max(light(-0.5, 0, 0.1), light(0.5, 0, 0.1)), 0, 90),
        "bridge": 1 - _clamp(skin - light(0, 0.05, 0.08), 0, 60),
        "smooth": _clamp(flat, 0.4, 1),
        "neck": _clamp(neck, 0, 90),
        "tone": GRAY_TONE,
        "high": 1 - _clamp(frame.y / frame.maps.height, 0.4, 1),
    }
    if frame.maps.skin:
        features["tone"] = sum(frame.tone(u, v, 0.07) for u, v in _CHEEKS) / len(_CHEEKS)

    def plausible() -> bool:
        return all(features.get(name, 1.0) >= least for name, least in _MINIMUM.items())

    # From cheap to expensive: most pairs stop at the first line.
    if not plausible() or not _is_eye_pair(frame, left, right, skin):
        return None
    features["closed"] = _clamp(_enclosure(frame, skin), 0.5, 1)
    features["mouth"] = _clamp(_mouth(frame, skin), 0, 80)
    hair = [abs(skin - light(u, v, 0.12)) for u in (-0.4, 0.0, 0.4) for v in (-0.8, -1.2)]
    beside = [max(skin - light(u, v, 0.1) for v in (0.0, 0.4)) for u in (-1.0, 1.0)]
    features["hair"] = _clamp(sum(hair) / len(hair), 0, 100)
    features["beside"] = _clamp(min(beside), -20, 80)
    if not plausible():
        return None
    return skin, features


def _face_width(frame: _Frame, skin: float) -> float:
    """Skin from cheek to cheek, measured under the eyes; bounded by the eye distance."""
    spans = []
    for v in (0.3, 0.4, 0.5, 0.6):
        span = 0.0
        for side in (-1, 1):
            u = 0.3
            while u < 1.3:
                value = frame.pixel(side * u, v)
                if value is None or skin - value > 30:
                    break
                u += 0.04
            span += u
        spans.append(span)
    spans.sort()
    return min(2.2, max(1.6, spans[2])) * frame.unit


def _pairs(maps: _Maps, eyes: Sequence[_Eye]) -> list[tuple[_Eye, _Eye]]:
    """Eye pairs with possible distance, size and tilt."""
    longest = MAX_EYE_DISTANCE * min(maps.width, maps.height)
    found = []
    for i, first in enumerate(eyes):
        for second in eyes[i + 1 :]:
            left, right = (first, second) if first.x < second.x else (second, first)
            dx, dy = right.x - left.x, right.y - left.y
            distance = math.hypot(dx, dy)
            if (
                MIN_EYE_DISTANCE <= distance <= longest
                and abs(dy) <= MAX_EYE_SLOPE * dx
                and 0.17 * distance <= max(left.size, right.size) <= 0.75 * distance
            ):
                found.append((left, right))
    return found


def _paired_faces(maps: _Maps, eyes: Sequence[_Eye], floor: float) -> list[_Face]:
    """Faces with two visible eyes at any tilt, open or closed."""
    found = []
    for left, right in _pairs(maps, eyes):
        frame = _Frame(maps, left, right)
        evidence = _evidence(frame, left, right)
        if evidence is None:
            continue
        skin, features = evidence
        logit = _BIAS + sum(weight * features[name] for name, weight in _WEIGHTS.items())
        score = 1 / (1 + math.exp(-logit))
        if score >= floor:
            cx, cy = frame.point(0, FACE_BELOW_EYES)
            found.append(_Face(cx, cy, _face_width(frame, skin), score))
    return found


def _components(mask: Sequence[int], width: int, height: int) -> list[list[int]]:
    """4-connected components of the mask as lists of pixel indexes."""
    left = bytearray(mask)
    found = []
    for start in range(width * height):
        if not left[start]:
            continue
        left[start] = 0
        pixels = [start]
        for index in pixels:  # grows while iterating: breadth-first fill
            x = index % width
            for near, inside in (
                (index - width, index >= width),
                (index - 1, x > 0),
                (index + 1, x < width - 1),
                (index + width, index < width * (height - 1)),
            ):
                if inside and left[near]:
                    left[near] = 0
                    pixels.append(near)
        found.append(pixels)
    return found


def _average(image: Image.Image, box: tuple[float, float, float, float]) -> tuple[int, ...] | None:
    """Mean color of the box clamped to the image, or None if it lies outside."""
    left, top = max(0, round(box[0])), max(0, round(box[1]))
    right, bottom = min(image.width, round(box[2])), min(image.height, round(box[3]))
    if left >= right or top >= bottom:
        return None
    pixel = image.crop((left, top, right, bottom)).resize((1, 1), Image.Resampling.BOX)
    return tuple(pixel.tobytes())


def _framed_by_hair(work: Image.Image, box: tuple[int, int, int, int]) -> bool:
    """The color above the skin continues down at least one side of it."""
    x0, y0, x1, y1 = box
    near, far = 0.1 * (x1 - x0), 0.4 * (x1 - x0)
    above = _average(work, (x0, y0 - far, x1, y0 - near))
    middle = (y0 + y1) / 2
    beside = (
        _average(work, (x0 - far, y0, x0 - near, middle)),
        _average(work, (x1 + near, y0, x1 + far, middle)),
    )
    return above is not None and any(
        side is not None and math.dist(above, side) < 60 for side in beside
    )


def _outlined_faces(maps: _Maps, work: Image.Image, eyes: Sequence[_Eye]) -> list[_Face]:
    """Profiles and lowered eyes: one eye in a compact patch of skin under hair."""
    if not maps.mask:
        return []
    found = []
    for pixels in _components(maps.mask, maps.width, maps.height):
        if len(pixels) < MIN_PATCH_PX:
            continue
        columns = [i % maps.width for i in pixels]
        x0, x1 = min(columns), max(columns) + 1
        y0, y1 = pixels[0] // maps.width, max(pixels) // maps.width + 1
        wide, tall = x1 - x0, y1 - y0
        fill = len(pixels) / (wide * tall)
        if not 0.9 <= tall / wide <= 2.6 or fill < 0.5 or y0 + y1 > 0.8 * maps.height:
            continue
        inside = [
            e.score
            for e in eyes
            if x0 - 2 <= e.x <= x1 + 1 and y0 - 2 <= e.y <= y0 + 0.65 * tall and e.size < 0.6 * wide
        ]
        if inside and _framed_by_hair(work, (x0, y0, x1, y1)):
            # Weaker evidence than a pair of eyes, so the score stays low.
            score = 0.5 + 0.15 * min(1.0, max(inside))
            found.append(_Face((x0 + x1) / 2, (y0 + y1) / 2, max(wide, 0.85 * tall), score))
    return found


def _on_body(face: _Face, head: _Face) -> bool:
    """The candidate lies on the body under a head: a bow, a lapel, a hand."""
    return (
        face.score < head.score + 0.3
        and face.width < 2.3 * head.width
        and 0.7 * head.width < face.cy - head.cy < 7 * head.width
        and abs(face.cx - head.cx) < 1.9 * head.width
    )


def _merge(face: _Face, others: Sequence[_Face]) -> _Face:
    """Typical position and size of all good matches of one head: a single one is imprecise."""
    same = [
        o
        for o in others
        if math.hypot(o.cx - face.cx, o.cy - face.cy) < 0.5 * max(face.width, o.width)
        and o.width < 2 * face.width
        and o.score >= 0.8 * face.score
    ]
    widths = sorted(o.width for o in same)
    wide = widths[len(widths) // 2]
    core = [o for o in same if o.width >= 0.8 * wide]
    cx = sum(o.cx for o in core) / len(core)
    cy = sum(o.cy for o in core) / len(core)
    return _Face(cx, cy, wide, face.score)


def _distinct(faces: Sequence[_Face]) -> list[_Face]:
    """One face per character, best first."""
    ranked = sorted(faces, key=lambda f: (-f.score, f.cy, f.cx, f.width))
    kept: list[_Face] = []
    for face in ranked:
        if all(
            math.hypot(face.cx - k.cx, face.cy - k.cy) > 1.35 * max(face.width, k.width)
            for k in kept
        ):
            kept.append(_merge(face, ranked))
    # A much smaller match in the same picture is a texture: strands, folds, fingers.
    return [
        f
        for f in kept
        if f.width >= MIN_RELATIVE_WIDTH * kept[0].width
        and not any(_on_body(f, head) for head in kept)
    ]


def _crown(work: Image.Image, face: _Face) -> float:
    """Distance from the face center up to where the color of the hair ends."""
    pixels = work.load()
    heights = []
    for part in (-0.6, -0.4, -0.2, 0.0, 0.2, 0.4, 0.6):
        x = round(face.cx + part * face.width)
        if not 0 <= x < work.width:
            continue
        # Colors from just above the forehead to the top of the image.
        start = max(0, round(face.cy - 0.6 * face.width))
        column = [pixels[x, y] for y in range(start, -1, -1)]
        root = sorted(column[: max(1, round(0.45 * face.width))], key=lambda c: (sum(c), c))
        hair = root[len(root) // 2]
        last = 0
        for i, color in enumerate(column):
            if i - last > 0.4 * face.width:
                break
            if math.dist(color, hair) < 60:
                last = i
        # A column that never ends is a backdrop of the same color, or hair cut by the edge.
        if last < len(column) - 1:
            heights.append(face.cy - start + last)
    if not heights:
        return 0.0
    heights.sort()
    crown = heights[-1 - len(heights) // 4]  # the upper quartile: a bun counts, a stray lock not
    return min(crown, MAX_CROWN * face.width)


def _view_faces(image: Image.Image, side: int, mirrored: bool, work: Image.Image) -> list[_Face]:
    """Faces found in one resampling of the image, in pixels of the working copy."""
    if mirrored:
        image = ImageOps.mirror(image)
    view = _shrink(image, side)
    maps = _Maps(view, _shrink(image, 2 * side))
    eyes = _eyes(maps)
    faces = _distinct(_paired_faces(maps, eyes, VIEW_SCORE) + _outlined_faces(maps, view, eyes))
    across, down = work.width / view.width, work.height / view.height
    return [
        _Face(
            (view.width - f.cx if mirrored else f.cx) * across,
            f.cy * down,
            f.width * across,
            f.score,
        )
        for f in faces
    ]


def _agreed(face: _Face, views: Sequence[Sequence[_Face]]) -> float:
    """The second best score of the face among the views: one lucky match is not enough."""
    scores = [
        max(
            (
                o.score
                for o in view
                if math.hypot(o.cx - face.cx, o.cy - face.cy) < 0.6 * max(o.width, face.width)
                and 0.5 < o.width / face.width < 2
            ),
            default=0.0,
        )
        for view in views
    ]
    return sorted(scores)[-2]


def _find_faces(image: Image.Image, work: Image.Image, floor: float) -> list[_Face]:
    """Heads seen in at least two views, best first.

    Thin lines change with every resampling, and with them a lash or a chance pair of
    strands. A real face survives that, a false one rarely does.
    """
    views = [_view_faces(image, side, mirrored, work) for side, mirrored in VIEWS]
    voted = [replace(f, score=_agreed(f, views)) for view in views for f in view]
    faces = _distinct([f for f in voted if f.score >= max(floor, VIEW_SCORE)])
    return [replace(f, crown=_crown(work, f)) for f in faces]


def _frame_head(
    face: _Face, others: Sequence[_Face], size: tuple[int, int]
) -> tuple[float, float, float]:
    """Left, top and side of the crop in working-copy pixels.

    A second face in the reference confuses IP-Adapter: if one gets into the
    square, the square becomes smaller or moves aside, as far as that pays off.
    """
    width, height = size
    full = max(CROP_SIDE * face.width, HAIR_MARGIN * face.crown / FACE_LEVEL)
    best = (math.inf, 0.0, 0.0, 1.0)
    for shrink in (1.0, 0.9, 0.8, 0.7):
        side = min(shrink * full, width, height)
        level = min(MAX_FACE_LEVEL, max(FACE_LEVEL, HAIR_MARGIN * face.crown / side))
        top = min(max(face.cy - level * side, 0.0), height - side)
        for shift in (0.0, -0.06, 0.06, -0.12, 0.12):
            left = min(max(face.cx - (0.5 + shift) * side, 0.0), width - side)
            cost = 1.5 * (1 - shrink) + abs(shift)
            for other in others:
                half = other.width / 2
                across = min(left + side, other.cx + half) - max(left, other.cx - half)
                down = min(top + side, other.cy + half) - max(top, other.cy - half)
                cost += 2 * max(0.0, across) * max(0.0, down) / other.width**2
            if cost < best[0] - 1e-9:
                best = (cost, left, top, side)
    return best[1:]


def _iou(a: Crop, b: Crop) -> float:
    overlap_x = min(a.x + a.side, b.x + b.side) - max(a.x, b.x)
    overlap_y = min(a.y + a.side, b.y + b.side) - max(a.y, b.y)
    common = max(0, overlap_x) * max(0, overlap_y)
    return common / (a.side**2 + b.side**2 - common)


def _fallback(work: Image.Image, size: tuple[int, int]) -> Crop:
    """The most detailed square in the upper part; upper center if nothing stands out."""
    width, height = work.size
    edges = bytearray(work.convert("L").filter(ImageFilter.FIND_EDGES).tobytes())
    for index in range(len(edges)):  # the filter copies border pixels as they are
        if index % width in (0, width - 1) or index // width in (0, height - 1):
            edges[index] = 0
    detail = _Integral(edges, width, height)
    side = max(1, round(0.75 * min(width, height)))
    step = max(1, side // 24)
    best = max(
        (
            detail.mean(x, y, x + side, y + side)
            - 4 * abs(2 * x + side - width) / width
            - 4 * y / height,
            -y,
            -x,
        )
        for y in range(0, (height - side) // 2 + 1, step)
        for x in range(0, width - side + 1, step)
    )
    scale = size[0] / width
    fitted = max(1, min(round(side * scale), *size))
    x = min(round(-best[2] * scale), size[0] - fitted)
    y = min(round(-best[1] * size[1] / height), size[1] - fitted)
    return Crop(x, y, fitted, 0.0, "fallback")


def find_crops(
    image: Image.Image,
    *,
    max_crops: int = DEFAULT_MAX_CROPS,
    min_score: float = DEFAULT_MIN_SCORE,
) -> list[Crop]:
    """Bust squares for the best max_crops heads, left to right, ties top to bottom.

    The image must be upright RGB. The result is never empty: without a
    confident head it holds one "fallback" crop with score 0.
    """
    if not 1 <= max_crops <= MAX_CROPS_LIMIT:
        raise RefCropError(f"max crops must be from 1 to {MAX_CROPS_LIMIT}, got {max_crops}")
    if not 0 <= min_score <= 1:
        raise RefCropError(f"min score must be from 0 to 1, got {min_score}")
    work = _shrink(image, WORK_SIDE)
    crops: list[Crop] = []
    scale_x, scale_y = image.width / work.width, image.height / work.height
    faces = _find_faces(image, work, min_score)
    for face in faces[:max_crops]:
        left, top, side = _frame_head(face, [f for f in faces if f is not face], work.size)
        fitted = max(1, min(round(side * scale_x), *image.size))
        x = min(round(left * scale_x), image.width - fitted)
        y = min(round(top * scale_y), image.height - fitted)
        crop = Crop(x, y, fitted, round(face.score, 4), "face")
        # In a small image two heads can clamp to nearly the same square.
        if all(_iou(crop, other) < 0.8 for other in crops):
            crops.append(crop)
    if not crops:
        return [_fallback(work, image.size)]
    return sorted(crops, key=lambda c: (c.x, c.y, c.side))


def _reference(image: Image.Image, crop: Crop, size: int) -> Image.Image:
    box = (crop.x, crop.y, crop.x + crop.side, crop.y + crop.side)
    return image.crop(box).resize((size, size), Image.Resampling.LANCZOS)


def _collect(inputs: Sequence[Path]) -> list[Path]:
    """Image files in the given order; folders expand to files sorted by name."""
    found: dict[Path, Path] = {}  # resolved -> as given, so a repeated file counts once
    for source in inputs:
        if source.is_file():
            files = [source]
        elif source.is_dir():
            files = sorted(
                (
                    p
                    for p in source.iterdir()
                    if p.is_file()
                    and p.suffix.lower() in IMAGE_SUFFIXES
                    and not _CROP_NAME.search(p.name)
                ),
                key=lambda p: p.name,
            )
            if not files:
                raise RefCropError(f"no images in {source}")
        else:
            raise RefCropError(f"input not found: {source}")
        for path in files:
            found.setdefault(path.resolve(), path)
    return list(found.values())


def _unique_stems(sources: Sequence[Path]) -> list[str]:
    """Output name prefixes; 01.png and 01.jpg become 01 and 01-2."""
    taken: set[str] = set()
    stems = []
    for source in sources:
        stem, number = source.stem, 1
        while stem.lower() in taken:
            number += 1
            stem = f"{source.stem}-{number}"
        taken.add(stem.lower())
        stems.append(stem)
    return stems


def _load(source: Path) -> Image.Image:
    try:
        with Image.open(source) as image:
            return _normalize(image)
    except (OSError, SyntaxError, ValueError, Image.DecompressionBombError) as e:
        raise RefCropError(f"read image {source}: {e}") from e


def crop_references(
    inputs: Sequence[Path],
    out: Path,
    *,
    size: int = DEFAULT_SIZE,
    max_crops: int = DEFAULT_MAX_CROPS,
    min_score: float = DEFAULT_MIN_SCORE,
    manifest: Path | None = None,
) -> list[Path]:
    """Crop every input image into out and write the manifest.

    Returns the written files, the manifest last. File names in the manifest
    are relative to out.
    """
    if not MIN_SIZE <= size <= MAX_SIZE:
        raise RefCropError(f"size must be from {MIN_SIZE} to {MAX_SIZE}, got {size}")
    manifest = manifest or out / "manifest.json"
    sources = _collect(inputs)
    originals = {path.resolve() for path in sources}
    written: list[Path] = []
    entries: list[dict[str, Any]] = []
    for source, stem in zip(sources, _unique_stems(sources), strict=True):
        image = _load(source)
        records: list[dict[str, Any]] = []
        for index, crop in enumerate(find_crops(image, max_crops=max_crops, min_score=min_score)):
            target = out / f"{stem}.crop-{index:02d}.png"
            if target.resolve() in originals:
                raise RefCropError(f"{target} is an input image, choose another --out")
            try:
                out.mkdir(parents=True, exist_ok=True)
                _reference(image, crop, size).save(target)
            except OSError as e:
                raise RefCropError(f"write image {target}: {e}") from e
            written.append(target)
            records.append(
                {
                    "index": index,
                    "file": target.name,
                    "x": crop.x,
                    "y": crop.y,
                    "w": crop.side,
                    "h": crop.side,
                    "score": crop.score,
                    "method": crop.method,
                }
            )
        entries.append(
            {
                "source": source.as_posix(),
                "width": image.width,
                "height": image.height,
                "crops": records,
            }
        )
    document = {
        "tool": TOOL,
        "version": MANIFEST_VERSION,
        "size": size,
        "max_crops": max_crops,
        "sources": entries,
    }
    if manifest.resolve() in originals:
        raise RefCropError(f"{manifest} is an input image, choose another --manifest")
    try:
        manifest.parent.mkdir(parents=True, exist_ok=True)
        text = json.dumps(document, ensure_ascii=False, indent=2) + "\n"
        manifest.write_text(text, encoding="utf-8", newline="\n")
    except OSError as e:
        raise RefCropError(f"write manifest {manifest}: {e}") from e
    return [*written, manifest]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=(__doc__ or "").partition("\n")[0])
    parser.add_argument("inputs", nargs="+", type=Path, help="images and folders of images")
    parser.add_argument("--out", type=Path, required=True, help="folder for the crops")
    parser.add_argument("--size", type=int, default=DEFAULT_SIZE, help="side of a crop, px")
    parser.add_argument(
        "--max-crops", type=int, default=DEFAULT_MAX_CROPS, help="most crops per image"
    )
    parser.add_argument("--manifest", type=Path, help="default: manifest.json in --out")
    parser.add_argument(
        "--min-score",
        type=float,
        default=DEFAULT_MIN_SCORE,
        help="confidence from 0 to 1 a head needs; lower finds more and errs more",
    )
    args = parser.parse_args(argv)
    try:
        written = crop_references(
            args.inputs,
            args.out,
            size=args.size,
            max_crops=args.max_crops,
            min_score=args.min_score,
            manifest=args.manifest,
        )
    except RefCropError as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    for path in written:
        print(path)
    return 0


if __name__ == "__main__":
    sys.exit(main())

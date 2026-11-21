"""Reading order for manga panels.

Panel detection (a model) returns boxes in arbitrary order. Manga is read
top to bottom by row, and right to left inside a row. Panels belong to the
same row when their vertical overlap is large relative to the shorter panel.
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class Panel:
    id: str
    x: float
    y: float
    w: float
    h: float

    @property
    def bottom(self) -> float:
        return self.y + self.h

    @property
    def right(self) -> float:
        return self.x + self.w


def _vertical_overlap(a: Panel, b: Panel) -> float:
    return max(0.0, min(a.bottom, b.bottom) - max(a.y, b.y))


def reading_order(
    panels: list[Panel], *, rtl: bool = True, row_overlap: float = 0.5
) -> list[Panel]:
    """Return panels in reading order.

    rtl=True is Japanese manga; rtl=False is webtoon/western order.
    row_overlap is the share of the shorter panel's height two panels must
    overlap to be treated as one row.
    """
    if not 0 < row_overlap <= 1:
        raise ValueError("row_overlap must be in (0, 1]")

    rows: list[list[Panel]] = []
    for p in sorted(panels, key=lambda p: (p.y, -p.right if rtl else p.x)):
        for row in rows:
            anchor = row[0]
            shorter = min(anchor.h, p.h)
            if shorter > 0 and _vertical_overlap(anchor, p) / shorter >= row_overlap:
                row.append(p)
                break
        else:
            rows.append([p])

    ordered: list[Panel] = []
    for row in sorted(rows, key=lambda r: min(p.y for p in r)):
        ordered.extend(sorted(row, key=lambda p: -p.right if rtl else p.x))
    return ordered

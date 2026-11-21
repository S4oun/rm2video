import pytest

from rm2v_ml.reading_order import Panel, reading_order

# A typical 2x2 page plus a wide panel at the bottom:
#  [B][A]
#  [D][C]
#  [  E ]
PAGE = [
    Panel("E", 0, 420, 400, 150),
    Panel("D", 0, 210, 190, 200),
    Panel("A", 210, 0, 190, 200),
    Panel("C", 210, 215, 190, 190),
    Panel("B", 0, 5, 190, 195),
]


def ids(panels):
    return [p.id for p in panels]


def test_manga_reads_right_to_left_by_row():
    assert ids(reading_order(PAGE)) == ["A", "B", "C", "D", "E"]


def test_webtoon_reads_left_to_right():
    assert ids(reading_order(PAGE, rtl=False)) == ["B", "A", "D", "C", "E"]


def test_empty_page():
    assert reading_order([]) == []


def test_rejects_bad_overlap():
    with pytest.raises(ValueError):
        reading_order(PAGE, row_overlap=0)

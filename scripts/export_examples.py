"""Copy a pipeline run's output into contracts/examples.

Usage: export_examples.py <project_dir> <examples_dir>
"""

import json
import sys
from pathlib import Path


def main() -> int:
    if len(sys.argv) != 3:
        print(__doc__, file=sys.stderr)
        return 2
    project_dir, examples_dir = Path(sys.argv[1]), Path(sys.argv[2])
    examples_dir.mkdir(parents=True, exist_ok=True)

    project = json.loads((project_dir / "project.json").read_text(encoding="utf-8"))
    scenes = json.loads((project_dir / "chapter-001.scenes.json").read_text(encoding="utf-8"))
    manga = json.loads((project_dir / "chapter-001.manga.json").read_text(encoding="utf-8"))

    examples = {
        "story_bible": project["story_bible"],
        "scenes": scenes,
        "character_bible": manga["character_bible"],
        "manga_chapter": manga["manga_chapter"],
    }
    for name, payload in examples.items():
        text = json.dumps(payload, ensure_ascii=False, indent=2) + "\n"
        (examples_dir / f"{name}.json").write_text(text, encoding="utf-8", newline="\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())

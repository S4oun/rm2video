"""Validation of payloads against the shared JSON Schemas in /contracts."""

from __future__ import annotations

import json
from functools import cache
from pathlib import Path
from typing import Any

from jsonschema import Draft202012Validator

CONTRACTS_DIR = Path(__file__).resolve().parents[3] / "contracts"


@cache
def validator(name: str) -> Draft202012Validator:
    """Return a validator for contracts/<name>.schema.json."""
    schema = json.loads((CONTRACTS_DIR / f"{name}.schema.json").read_text(encoding="utf-8"))
    Draft202012Validator.check_schema(schema)
    return Draft202012Validator(schema)


def errors(name: str, payload: Any) -> list[str]:
    """Human-readable validation errors; empty list means valid.

    Used to feed errors back to an LLM when its output is rejected.
    """
    return [
        f"{'/'.join(map(str, e.absolute_path)) or '<root>'}: {e.message}"
        for e in sorted(validator(name).iter_errors(payload), key=lambda e: list(e.absolute_path))
    ]

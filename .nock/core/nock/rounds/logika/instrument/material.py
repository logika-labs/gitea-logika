"""The logika instrument subround's material: the repository's `logika map`
when the run starts and its open items, after the first run only those in what
changed since the last one's commit; and its measure, how much the map's open
items grew since the last run."""

from __future__ import annotations

from typing import Any

from nock.logika import Instrument, Logika, Map, Since

# The open items its measure counts: params no rule reads, verdict-only events,
# decisions on a lookup that log nothing of what it looked for, and immaterial
# functions whose covering event is open.
COUNTED = ("unread", "verdicts", "decisions", "uncovered")


def instrument(subround: Any) -> str:
    trailer = str(subround.manifest.section("end")["trailer"])
    return Instrument(Map(subround.project), Since(subround.project, trailer)).render()


def unavailable(subround: Any) -> str:
    return Logika(subround.project).unavailable()


def measure(subround: Any, base: dict[str, Any]) -> tuple[int | None, str]:
    """How much `logika map`'s open items grew since the subround's baseline."""
    counts = Map(subround.project).counts()
    if counts is None:
        return None, "open items"
    before = (base.get("open") or {}) if base.get("subround") == subround.name else {}
    grown = sum(counts.get(kind, 0) for kind in COUNTED) - sum(
        int(before.get(kind) or 0) for kind in COUNTED
    )
    return max(grown, 0), "more open items in logika map"


def begun(subround: Any) -> dict[str, Any]:
    logika = Logika(subround.project)
    return {
        "ledger": logika.ledger.counts(logika.ledger.read()),
        "open": Map(subround.project).counts(),
    }


def kept(subround: Any, started: dict[str, Any]) -> dict[str, Any]:
    logika = Logika(subround.project)
    return {
        "ledger_before": started["ledger"],
        "ledger": logika.ledger.counts(logika.ledger.read()),
        "open_before": started["open"],
        "open": Map(subround.project).counts(),
    }


def problems(subround: Any) -> list[str]:
    return Logika(subround.project).problems()

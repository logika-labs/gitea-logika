"""What a Logika project's subrounds read (`logika.instrument` and
`logika.analytics` in `nock.rounds`). In a Logika project — a `logika.json`
ledger, and the `logika` CLI on PATH — **instrument** splits the code into
areas, an agent each, instrumenting it and writing its rules until `logika
map` leaves each item closed or with its reason; **analytics** declares what
is worth measuring (identities, dimensions, funnels, milestones, views).
`Instrument` and `Analytics` are what each reads; `Logika`, the ledger and
its problems; `Map`, what `logika map` leaves open."""

from __future__ import annotations

import json
import posixpath
import shutil
import subprocess
from pathlib import Path
from typing import TYPE_CHECKING, Any

from nock.errors import Failed, PreconditionError
from nock.git import Git, GitError
from nock.utils import read_json

if TYPE_CHECKING:
    from nock.project import Project

LEDGER = "logika.json"
PROGRAM = "logika"
SECTION_ROWS = 40
# What `logika map` leaves open, by kind: functions that log nothing, events whose
# params are all verdicts, events no rule reads.
OPEN = ("silent", "verdicts", "unread")
# The change kind an instrument run leaves an open item with, its target the item.
REASON = "reason"
# `logika map` reads the tree offline: past this it is stuck, not slow.
MAP_SECONDS = 300


def flattened(events: Any, prefix: str = "") -> list[tuple[str, dict[str, Any]]]:
    """Every declared event by its full path (`checkout.captured`), parents first."""
    found: list[tuple[str, dict[str, Any]]] = []
    for event in events if isinstance(events, list) else []:
        if isinstance(event, dict) and isinstance(event.get("name"), str):
            path = f"{prefix}{event['name']}"
            found.append((path, event))
            found += flattened(event.get("children"), f"{path}.")
    return found


def event_of(reference: Any) -> str:
    """The event an `event.param` reference names: `checkout.captured.order_id` → `checkout.captured`."""
    return str(reference).rsplit(".", 1)[0]


class Ledger:
    """The project's `logika.json`, as a subround reads it."""

    def __init__(self, project: Project) -> None:
        self.project = project

    @property
    def path(self) -> Path:
        return self.project.here / LEDGER

    def unavailable(self) -> str:
        """Why a logika subround cannot run here, or nothing when it can."""
        if not self.path.is_file():
            return f"not a Logika project: there is no {LEDGER} at {self.project.here}"
        if shutil.which(PROGRAM) is None:
            return f"`{PROGRAM}` is not on PATH: install the Logika CLI first"
        return ""

    def read(self) -> dict[str, Any]:
        try:
            ledger = read_json(self.path)
        except PreconditionError as error:
            raise Failed(f"{LEDGER} does not parse", str(error)) from error
        if not isinstance(ledger, dict):
            raise Failed(f"{LEDGER} is not a JSON object")
        return ledger

    def counts(self, ledger: dict[str, Any]) -> dict[str, int]:
        """What the ledger says must hold, in numbers: the next run compares."""
        events = [event for _, event in flattened(ledger.get("events"))]
        params = {
            name: param
            for name, param in (ledger.get("params") or {}).items()
            if isinstance(param, dict)
        }
        components = (ledger.get("map") or {}).get("components") or []
        return {
            "params": len(ledger.get("params") or {}),
            "events": len(events),
            "spans": sum(1 for event in events if "span" in event),
            "validated": sum(1 for event in events if event.get("validate")),
            "with_paths": sum(1 for event in events if (event.get("span") or {}).get("paths")),
            "with_timeout": sum(1 for event in events if (event.get("span") or {}).get("timeout")),
            "rules": len(ledger.get("rules") or []),
            "invariants": len(ledger.get("invariants") or []),
            "identities": sum(1 for param in params.values() if param.get("identity")),
            "dimensions": sum(1 for param in params.values() if param.get("dimension")),
            "funnels": len(ledger.get("funnels") or []),
            "milestones": len(ledger.get("milestones") or []),
            "views": len(ledger.get("views") or []),
            "components": len(components),
            "instrumented": sum(
                1 for item in components if isinstance(item, dict) and item.get("instrumented")
            ),
        }


class Logika:
    """A Logika project as its subrounds read it: the ledger, the commits
    that changed it, and what its end finds wrong."""

    def __init__(self, project: Project) -> None:
        self.project = project
        self.ledger = Ledger(project)

    def unavailable(self) -> str:
        return self.ledger.unavailable()

    def changes(self, since: str | None) -> list[str]:
        """The commits that changed the ledger since `since`, newest first."""
        try:
            output = Git(self.project.here)(
                "log",
                "--format=%ad %s",
                "--date=short",
                *([f"--since={since}"] if since else []),
                f"--max-count={SECTION_ROWS}",
                "HEAD",
                "--",
                LEDGER,
            )
        except GitError:
            return []
        return output.splitlines()

    def problems(self) -> list[str]:
        """The ledger parses."""
        try:
            self.ledger.read()
        except Failed as error:
            return [f"{error}: {error.value}" if error.value else str(error)]
        return []


class Analytics:
    """What the analytics part reads: what the ledger already measures — the
    params marked as identities or dimensions, the numeric ones, the funnels,
    milestones and views — beside the components, the history and the last
    run."""

    def __init__(self, logika: Logika, ledger: dict[str, Any], last: dict[str, Any] | None) -> None:
        self.logika = logika
        self.ledger = ledger
        self.last = last
        self.since = last.get("finished") if last else None

    def components(self) -> str:
        components = (self.ledger.get("map") or {}).get("components") or []
        if not components:
            return "# Components\n\nThe map names none: the whole repository is one component."
        lines = [
            "# Components",
            "",
            "Commits since the last run touching each component's paths: where "
            "behaviour may have moved past the ledger.",
            "",
            "component,paths,languages,instrumented,commits_since,strategy",
        ]
        for component in components:
            if not isinstance(component, dict):
                continue
            paths = [str(path) for path in component.get("paths") or []]
            strategy = " ".join(str(component.get("strategy") or "-").split())
            lines.append(
                ",".join(
                    [
                        str(component.get("name", "?")),
                        " ".join(paths) or "-",
                        " ".join(str(language) for language in component.get("languages") or []),
                        "yes" if component.get("instrumented") else "no",
                        str(self.commits_touching(paths)),
                        json.dumps(strategy[:200] + ("…" if len(strategy) > 200 else "")),
                    ]
                )
            )
        return "\n".join(lines)

    def commits_touching(self, paths: list[str]) -> int | str:
        if not paths:
            return "-"
        try:
            return int(
                Git(self.logika.project.here)(
                    "rev-list",
                    "--count",
                    *([f"--since={self.since}"] if self.since else []),
                    "HEAD",
                    "--",
                    *paths,
                )
            )
        except (GitError, ValueError):
            return "-"

    def direction(self) -> str:
        changes = self.logika.changes(self.since)
        since = f"since the last run ({self.since})" if self.since else "so far"
        if not changes:
            return f"# The ledger's history\n\nNo commit changed `{LEDGER}` {since}."
        return "\n".join(
            ["# The ledger's history", "", f"Commits that changed `{LEDGER}` {since}:", ""]
            + [f"- {line}" for line in changes]
        )

    def previous(self) -> str:
        if not self.last:
            return "# The last run\n\nThis is the first run."
        lines = [
            f"# The last run ({self.last['run']})",
            "",
            str(self.last["summary"]),
            "",
        ]
        for change in self.last.get("changes", []):
            lines.append(
                f"- {change.get('kind')} {change.get('target')}: expected {change.get('expect')}"
                + (f" (tested: {change['tested']})" if change.get("tested") else "")
            )
        if self.last.get("notes"):
            lines += ["", f"Notes it left: {self.last['notes']}"]
        return "\n".join(lines)

    def render(self) -> str:
        sections = [
            self.measured(),
            self.params(),
            self.declared(),
            self.components(),
            self.direction(),
            self.previous(),
        ]
        return "\n\n".join(section for section in sections if section) + "\n"

    def measured(self) -> str:
        counts = self.logika.ledger.counts(self.ledger)
        return (
            f"# What the ledger measures\n\n`{LEDGER}`, ledger `{self.ledger.get('ledger', '?')}`: "
            f"{counts['events']} events, {counts['params']} params ({counts['identities']} "
            f"identities, {counts['dimensions']} dimensions), {counts['funnels']} funnels, "
            f"{counts['milestones']} milestones, {counts['views']} views. Every declared event "
            "and numeric param is measured already; identities, dimensions, funnels, "
            "milestones and views are declared."
        )

    def params(self) -> str:
        params = {
            name: param
            for name, param in (self.ledger.get("params") or {}).items()
            if isinstance(param, dict)
        }
        if not params:
            return "# Params\n\nThe ledger declares none yet."
        carried: dict[str, list[str]] = {}
        for path, event in flattened(self.ledger.get("events")):
            for param in event.get("params") or []:
                carried.setdefault(str(param), []).append(path)
        lines = [
            "# Params",
            "",
            "Each param, its flags and the events that carry it: an identity is someone or "
            "something worth following (actives, retention, funnels); a dimension a small "
            "stable set worth breaking down by, never an id.",
            "",
            "param,type,identity,dimension,pii,events",
        ]
        for name, param in params.items():
            lines.append(
                ",".join(
                    [
                        name,
                        str(param.get("type", "?")),
                        "yes" if param.get("identity") else "-",
                        "yes" if param.get("dimension") else "-",
                        "yes" if param.get("pii") else "-",
                        " ".join(carried.get(name, [])) or "-",
                    ]
                )
            )
        return "\n".join(lines)

    def declared(self) -> str:
        lines = ["# Funnels, milestones and views", ""]
        for funnel in self.ledger.get("funnels") or []:
            if isinstance(funnel, dict):
                steps = " → ".join(map(str, funnel.get("steps") or []))
                lines.append(
                    f"- funnel `{funnel.get('name')}` within {funnel.get('within')}: {steps}"
                )
        for milestone in self.ledger.get("milestones") or []:
            if isinstance(milestone, dict):
                lines.append(
                    f"- milestone `{milestone.get('name')}`: {milestone.get('from')} → {milestone.get('to')}"
                )
        for view in self.ledger.get("views") or []:
            if isinstance(view, dict):
                lines.append(f"- view `{view.get('name')}`: {len(view.get('panels') or [])} panels")
        if len(lines) == 2:
            lines.append("None yet.")
        return "\n".join(lines)


class Map:
    """`logika map --json` at the repository's root: what logs nothing, what
    logs only its verdicts and what no rule reads, as the open items an
    instrument run closes."""

    def __init__(self, project: Project) -> None:
        self.project = project

    def read(self) -> dict[str, Any]:
        """The map, or `Failed` saying why there is none."""
        command = f"`{PROGRAM} map --json`"
        try:
            done = subprocess.run(
                # Found as PATH and PATHEXT say: Windows runs a `logika.cmd` only by its full name.
                [shutil.which(PROGRAM) or PROGRAM, "map", "--json"],
                cwd=self.project.here,
                capture_output=True,
                text=True,
                encoding="utf-8",
                timeout=MAP_SECONDS,
            )
        except (OSError, subprocess.TimeoutExpired) as error:
            raise Failed(f"{command} did not run: {error}") from error
        if done.returncode:
            said = (done.stderr or done.stdout).strip().splitlines()
            raise Failed(f"{command} exited {done.returncode}" + (f": {said[-1]}" if said else ""))
        try:
            found = json.loads(done.stdout)
        except json.JSONDecodeError as error:
            raise Failed(f"{command} printed no JSON: {error}") from error
        if not isinstance(found, dict):
            raise Failed(f"{command} printed no JSON object")
        return found

    def counts(self) -> dict[str, int] | None:
        """The open items by kind, or nothing when the map can't be read."""
        try:
            counts = self.read().get("counts")
        except Failed:
            return None
        if not isinstance(counts, dict):
            return None
        return {kind: int(counts.get(kind) or 0) for kind in OPEN}


def items(found: dict[str, Any]) -> list[str]:
    """Each open item as a run's submission names it: `silent <file>
    <function>`, the file from the repository root; `verdicts <event>`;
    `unread <event>`."""
    base = str(found.get("path") or ".")
    opened = found.get("open")
    if not isinstance(opened, dict):
        return []
    listed: list[str] = []
    for entry in opened.get("silent") or []:
        if isinstance(entry, dict):
            file = posixpath.normpath(posixpath.join(base, str(entry.get("file"))))
            listed += [f"silent {file} {function}" for function in entry.get("functions") or []]
    for kind in OPEN[1:]:
        listed += [f"{kind} {event}" for event in opened.get(kind) or []]
    return listed


class Instrument:
    """What an instrument run reads: the repository's map when it starts —
    its counts, its directories and each open item — and the reasons earlier
    instrument runs left items open with (changes of kind `reason`, by
    their target, the latest standing)."""

    def __init__(self, mapping: Map, runs: list[dict[str, Any]]) -> None:
        self.mapping = mapping
        self.reasons: dict[str, str] = {}
        for record in runs:
            for change in record.get("changes") or []:
                if change.get("kind") == REASON:
                    self.reasons[str(change.get("target"))] = str(change.get("why"))

    def render(self) -> str:
        try:
            found = self.mapping.read()
        except Failed as error:
            sections = [f"# The map\n\n{error}: run it yourself.", self.earlier()]
        else:
            sections = [self.overview(found), self.directories(found), self.open(found)]
        return "\n\n".join(section for section in sections if section) + "\n"

    def overview(self, found: dict[str, Any]) -> str:
        counts = found.get("counts")
        counts = counts if isinstance(counts, dict) else {}
        left = ", ".join(f"{int(counts.get(kind) or 0)} {kind}" for kind in OPEN)
        return (
            f"# The map\n\n`{PROGRAM} map --json` at the repository's root when the run "
            f"started: {found.get('mode', '?')}, {found.get('files', '?')} files, "
            f"{found.get('events', '?')} events; open: {left}."
        )

    def directories(self, found: dict[str, Any]) -> str:
        listed = [entry for entry in found.get("directories") or [] if isinstance(entry, dict)]
        if not listed:
            return ""
        return "\n".join(
            [
                "# Directories",
                "",
                f"Each one's events and open items; `{PROGRAM} map <path>` maps one alone.",
                "",
            ]
            + [
                f"- {entry.get('path')}: {entry.get('events', 0)} events, "
                f"{entry.get('open', 0)} open"
                for entry in listed
            ]
        )

    def open(self, found: dict[str, Any]) -> str:
        listed = items(found)
        if not listed:
            return "# Open items\n\nNone: the map leaves nothing open."
        return "\n".join(
            [
                "# Open items",
                "",
                "Each as a submission's target names it. `left:` is the reason an earlier "
                "run gave: keep it, or close the item.",
                "",
            ]
            + [
                f"- {item}" + (f" — left: {self.reasons[item]}" if item in self.reasons else "")
                for item in listed
            ]
        )

    def earlier(self) -> str:
        if not self.reasons:
            return "# Reasons given\n\nNo earlier instrument run left an item with a reason."
        return "\n".join(
            ["# Reasons given", "", "What earlier instrument runs left open, and why:", ""]
            + [f"- {item} — left: {reason}" for item, reason in self.reasons.items()]
        )

"""What a Logika project's subrounds read (`logika.instrument` and
`logika.analytics` in `nock.rounds`). In a Logika project — a `logika.json`
ledger, and the `logika` CLI on PATH — **instrument** splits the code into
areas, an agent each, instrumenting it and writing its rules until `logika
map` leaves each item logged, immaterial or open with its reason;
**analytics**
declares what is worth measuring (identities, dimensions, funnels,
milestones, views). `Instrument` and `Analytics` are what each reads;
`Logika`, the ledger and its problems; `Map`, what `logika map` leaves open;
`Since`, what changed since the last instrument run's commit, which its
trailer (`[end] trailer`, `Logika-Instrument`) marks."""

from __future__ import annotations

import json
import posixpath
import re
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
# What `logika map` leaves open and counts, by kind: functions that log nothing,
# events whose params are all verdicts, functions deciding on a lookup without
# logging what it looked for, params no rule reads (`event.param`), and functions
# marked immaterial whose covering event is itself open.
OPEN = ("silent", "verdicts", "decisions", "unread", "uncovered")
# The kinds the map lists by file and function; the others it lists by event.
BY_FUNCTION = ("silent", "decisions", "uncovered")
# The ledger's sections that judge events: an event whose entries there changed
# is looked at again.
JUDGING = ("rules", "invariants", "rates")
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
        components = ledger.get("components") or []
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
        components = self.ledger.get("components") or []
        if not components:
            return f"# Components\n\n`{LEDGER}` names none: the whole repository is one component."
        lines = [
            "# Components",
            "",
            "Commits since the last run touching each component's paths: where "
            "behaviour may have moved past the ledger.",
            "",
            "component,paths,languages,instrumented,commits_since",
        ]
        for component in components:
            if not isinstance(component, dict):
                continue
            paths = [str(path) for path in component.get("paths") or []]
            lines.append(
                ",".join(
                    [
                        str(component.get("name", "?")),
                        " ".join(paths) or "-",
                        " ".join(str(language) for language in component.get("languages") or []),
                        "yes" if component.get("instrumented") else "no",
                        str(self.commits_touching(paths)),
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
    logs only its verdicts, the params no rule reads and what is marked
    immaterial under an open event, as the open items an instrument run
    closes."""

    def __init__(self, project: Project) -> None:
        self.project = project

    def read(self, full: bool = False) -> dict[str, Any]:
        """The map (`--full`, each file's functions and their lines, when
        `full`), or `Failed` saying why there is none."""
        arguments = ["map", "--json", *(["--full"] if full else [])]
        command = f"`{PROGRAM} {' '.join(arguments)}`"
        try:
            done = subprocess.run(
                # Found as PATH and PATHEXT say: Windows runs a `logika.cmd` only by its full name.
                [shutil.which(PROGRAM) or PROGRAM, *arguments],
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


def items(found: dict[str, Any]) -> list[tuple[str, set[str]]]:
    """Each open item as the material names it, with the events it is
    about: `silent <file> <function>` and `decisions <file> <function>`,
    the file from the repository root; `uncovered <file> <function>, covered
    by <event>`; `verdicts <event>`; `unread <event>.<param>`; and `copied
    <events>: <validate>`, a validate copied onto several events, which
    reads none of their params (the map lists it, never counts it)."""
    base = str(found.get("path") or ".")
    opened = found.get("open")
    if not isinstance(opened, dict):
        return []
    listed: list[tuple[str, set[str]]] = []
    for kind in OPEN:
        for entry in opened.get(kind) or []:
            if kind == "unread":
                listed.append((f"{kind} {entry}", {event_of(entry)}))
            elif kind not in BY_FUNCTION:
                listed.append((f"{kind} {entry}", {str(entry)}))
            elif isinstance(entry, dict):
                file = posixpath.normpath(posixpath.join(base, str(entry.get("file"))))
                functions = entry.get("functions") or []
                covering = entry.get("covered_by") or [None] * len(functions)
                listed += [
                    (named(kind, file, function, event), {str(event)} if event else set())
                    for function, event in zip(functions, covering, strict=False)
                ]
    for copied in opened.get("copied") or []:
        if isinstance(copied, dict):
            events = [str(event) for event in copied.get("events") or []]
            listed.append((f"copied {', '.join(events)}: {copied.get('validate')}", set(events)))
    return listed


def named(kind: str, file: str, function: Any, covered_by: Any = None) -> str:
    """A function's open item: `silent <file> <function>`, and for an
    uncovered one the open event it points at."""
    return f"{kind} {file} {function}" + (f", covered by {covered_by}" if covered_by else "")


def judging(ledger: dict[str, Any]) -> dict[str, str]:
    """What judges each declared event, as text to compare: its own entry
    (its children aside), its parent's span (whose `paths` may name it), and
    every rule, invariant and rate mentioning it."""
    events = flattened(ledger.get("events"))
    spans = {path: event.get("span") for path, event in events}
    entries = [entry for key in JUDGING for entry in ledger.get(key) or []]
    texts = [json.dumps(entry, sort_keys=True) for entry in entries]
    found: dict[str, str] = {}
    for path, event in events:
        named = re.compile(rf"(?<![\w.]){re.escape(path)}(?![\w])")
        found[path] = json.dumps(
            {
                "event": {key: value for key, value in event.items() if key != "children"},
                "parent": spans.get(path.rsplit(".", 1)[0]) if "." in path else None,
                "judged": [text for text in texts if named.search(text)],
            },
            sort_keys=True,
        )
    return found


class Since:
    """What changed since the last instrument run: the latest commit carrying
    its trailer, the lines its diff to HEAD touched in each file, and the
    events whose declaration or judging changed. No such commit means a first
    run, which covers everything."""

    def __init__(self, project: Project, trailer: str) -> None:
        self.git = Git(project.here)
        self.trailer = trailer
        self.commit = self.last()
        self.lines: dict[str, set[int]] = self.touched() if self.commit else {}
        self.events: set[str] = self.judged() if self.commit else set()

    def last(self) -> str | None:
        try:
            found = self.git("log", "-1", "--format=%H", "-E", f"--grep=^{self.trailer}: ", "HEAD")
        except GitError:
            return None
        return found or None

    def touched(self) -> dict[str, set[int]]:
        """Each file the diff changed, with the lines of HEAD's version it
        added, or next to which it removed some."""
        try:
            diff = self.git(
                "diff", "--relative", "--no-color", "--no-renames", "-U0", f"{self.commit}", "HEAD"
            )
        except GitError:
            return {}
        lines: dict[str, set[int]] = {}
        current: set[int] | None = None
        for line in diff.splitlines():
            if line.startswith("+++ "):
                name = line[4:]
                current = lines.setdefault(name[2:], set()) if name.startswith("b/") else None
            elif line.startswith("@@") and current is not None:
                hunk = re.match(r"@@ -\S+ \+(\d+)(?:,(\d+))? @@", line)
                if hunk:
                    start, count = int(hunk[1]), int(hunk[2] if hunk[2] is not None else 1)
                    current.update(range(start, start + count) if count else {max(start, 1)})
        return lines

    def judged(self) -> set[str]:
        """The events declared or judged differently than at the commit: new
        ones, changed ones, and those whose rules changed."""
        now = self.ledger("HEAD")
        before = self.ledger(str(self.commit))
        return {path for path, text in now.items() if before.get(path) != text}

    def ledger(self, revision: str) -> dict[str, str]:
        try:
            found = json.loads(self.git("show", f"{revision}:./{LEDGER}"))
        except (GitError, json.JSONDecodeError):
            return {}
        return judging(found) if isinstance(found, dict) else {}

    def said(self) -> str:
        """When the last run ended, as the material says it."""
        try:
            return self.git(
                "log",
                "-1",
                f"--format=%h of %ad, %(trailers:key={self.trailer},separator=%x2C )",
                "--date=short",
                str(self.commit),
            )
        except GitError:
            return str(self.commit)

    def touches(self, file: str, first: Any, last: Any) -> bool:
        """Whether the diff touched `file` between those lines (the whole
        file when the map gives no lines)."""
        lines = self.lines.get(file)
        if lines is None:
            return False
        if not isinstance(first, int) or not isinstance(last, int):
            return True
        return any(first <= line <= last for line in lines)

    def scoped(self, found: dict[str, Any]) -> tuple[set[str], set[str]]:
        """What changed, in the map's terms: the silent, deciding and
        uncovered functions the diff touched, as `items` names them, and the
        events logged in a function or line it touched or declared or judged
        differently."""
        base = str(found.get("path") or ".")
        functions: set[str] = set()
        events = set(self.events)
        for entry in found.get("breakdown") or []:
            if not isinstance(entry, dict):
                continue
            file = posixpath.normpath(posixpath.join(base, str(entry.get("file"))))
            for kind in BY_FUNCTION:
                for function in entry.get(kind) or []:
                    if self.touches(file, function.get("line"), function.get("end")):
                        functions.add(
                            named(kind, file, function.get("name"), function.get("covered_by"))
                        )
            logged = [
                (log, function.get("line"), function.get("end"))
                for function in entry.get("functions") or []
                for log in function.get("logs") or []
            ] + [(log, log.get("line"), log.get("line")) for log in entry.get("top") or []]
            events |= {
                str(log.get("event"))
                for log, first, last in logged
                if self.touches(file, first, last)
            }
        return functions, events


class Instrument:
    """What an instrument run reads: the repository's map when it starts —
    its counts, its directories and each open item — scoped, after the first
    run, to what changed since the last one's commit (`Since`)."""

    def __init__(self, mapping: Map, since: Since) -> None:
        self.mapping = mapping
        self.since = since

    def render(self) -> str:
        try:
            found = self.mapping.read(full=self.since.commit is not None)
        except Failed as error:
            sections = [f"# The map\n\n{error}: run it yourself.", self.window()]
        else:
            sections = [
                self.overview(found),
                self.window(),
                self.directories(found),
                self.open(found),
            ]
        return "\n\n".join(section for section in sections if section) + "\n"

    def overview(self, found: dict[str, Any]) -> str:
        counts = found.get("counts")
        counts = counts if isinstance(counts, dict) else {}
        left = ", ".join(f"{int(counts.get(kind) or 0)} {kind}" for kind in OPEN)
        entries = [entry for entry in found.get("immaterial") or [] if isinstance(entry, dict)]
        immaterial = sum(int(entry.get("functions") or 0) for entry in entries)
        dismissed = sum(int(entry.get("dismissed") or 0) for entry in entries)
        params = f" and {dismissed} param{'' if dismissed == 1 else 's'}" if dismissed else ""
        return (
            f"# The map\n\n`{PROGRAM} map --json` at the repository's root when the run "
            f"started: {int(found.get('files') or 0)} files, {int(found.get('events') or 0)} "
            f"events; open: {left}; immaterial: {immaterial} functions{params}, as "
            f"`{LEDGER}`'s `config.immaterial` names them."
        )

    def window(self) -> str:
        if self.since.commit is None:
            return (
                f"# What this run looks at\n\nNo commit carries a `{self.since.trailer}:` trailer: this "
                "is the first run, and it looks at the whole repository."
            )
        return (
            f"# What this run looks at\n\nThe last run ended at {self.since.said()}. This run "
            f"looks only at what changed since: {len(self.since.lines)} files, the functions "
            f"and lines the diff touched, and {len(self.since.events)} events declared or "
            f"judged differently in `{LEDGER}`. The open items below are those in it; "
            "the rest were looked at before."
        )

    def directories(self, found: dict[str, Any]) -> str:
        """Each directory's counts, on a first run, to split the code by."""
        listed = [entry for entry in found.get("directories") or [] if isinstance(entry, dict)]
        if not listed or self.since.commit is not None:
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
        if self.since.commit is not None:
            functions, events = self.since.scoped(found)
            listed = [
                (item, about) for item, about in listed if item in functions or about & events
            ]
        if not listed:
            return "# Open items\n\nNone in what this run looks at."
        return "\n".join(
            [
                "# Open items",
                "",
                "Each as `logika map` names it, in what this run looks at; the params no "
                "rule reads by event (`unread <event>: <param>, …`, each `<event>.<param>` "
                "to the map).",
                "",
            ]
            + [f"- {line}" for line in grouped([item for item, _ in listed])]
        )


def grouped(listed: list[str]) -> list[str]:
    """The items, the unread params of one event on one line where its first stands."""
    params: dict[str, list[str]] = {}
    for item in listed:
        if item.startswith("unread "):
            reference = item.removeprefix("unread ")
            params.setdefault(event_of(reference), []).append(reference.rsplit(".", 1)[-1])
    lines: list[str] = []
    for item in listed:
        if not item.startswith("unread "):
            lines.append(item)
            continue
        event = event_of(item.removeprefix("unread "))
        if event in params:
            lines.append(f"unread {event}: {', '.join(params.pop(event))}")
    return lines

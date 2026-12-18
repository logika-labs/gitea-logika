"""What each test file of a check depends on: recorded by a whole run of a
check with `record` (`record.py` for pytest, `record.mjs` for vitest), and
read by a branch run to choose the test files the branch's changes reach.

The map is `.nock/local/dependencies/NAME.json` on the main checkout, so
every worktree shares it. A whole run writes it only on the main branch's
code, unchanged; a CI workflow's runs (`checks.map_workflow`) can upload
that directory as artifacts named `nock-dependencies…`, which a branch run
fetches with `gh` when they are newer. A map serves while it is younger
than `checks.map_age` days, its lockfiles are unchanged and its commit is
the branch's or the main branch's history; otherwise the check runs whole."""

from __future__ import annotations

import functools
import hashlib
import json
import os
import shutil
import subprocess
import tempfile
import time
from collections.abc import Iterator
from contextlib import contextmanager
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any

from nock.git import Git, GitError
from nock.utils import PACKAGE, compiled, matches, write_atomic

if TYPE_CHECKING:
    from nock.project import Project

VERSION = 1
# What a recorder reads from its environment: the directory it writes its fragments to, the
# repository's root; and the version of the fragments it writes.
DIRECTORY = "NOCK_RECORD"
ROOT = "NOCK_RECORD_ROOT"
FORMAT = 1
ARTIFACT = "nock-dependencies"
# Seconds between two looks at the CI workflow's latest run.
FETCH_INTERVAL = 600
# Seconds `gh` may take to list the runs, and to download a run's maps.
GH_DEADLINE = 60
DAY = 86400
WILDCARDS = frozenset("*?[")


@dataclass
class Map:
    """Each test file's dependencies, as paths and globs (`dir/**` for a
    directory listed, a built program's sources), recorded at `commit` with
    the lockfiles' digests then."""

    commit: str
    recorded: float
    lockfiles: dict[str, str]
    tests: dict[str, list[str]]

    @classmethod
    def read(cls, path: Path) -> Map | None:
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
            if data.get("version") != VERSION:
                return None
            paths = data["paths"]
            return cls(
                str(data["commit"]),
                float(data["recorded"]),
                {str(key): str(value) for key, value in data["lockfiles"].items()},
                {
                    str(test): [paths[index] for index in indices]
                    for test, indices in data["tests"].items()
                },
            )
        except (OSError, ValueError, KeyError, TypeError, IndexError, AttributeError):
            return None

    def write(self, path: Path) -> None:
        """As JSON, each path once, the tests naming them by index."""
        paths = sorted({dependency for found in self.tests.values() for dependency in found})
        index = {dependency: number for number, dependency in enumerate(paths)}
        data = {
            "version": VERSION,
            "commit": self.commit,
            "recorded": self.recorded,
            "lockfiles": self.lockfiles,
            "paths": paths,
            "tests": {
                test: sorted(index[dependency] for dependency in self.tests[test])
                for test in sorted(self.tests)
            },
        }
        write_atomic(path, json.dumps(data, separators=(",", ":")) + "\n")

    @functools.cached_property
    def dependencies(self) -> tuple[set[str], list[str]]:
        """Every test file's dependencies together: the paths, and the globs."""
        every = {dependency for found in self.tests.values() for dependency in found}
        globs = [dependency for dependency in every if WILDCARDS.intersection(dependency)]
        return every - set(globs), globs

    def names(self, path: str) -> bool:
        """Whether a test file depends on `path`."""
        paths, globs = self.dependencies
        return path in paths or any(compiled(glob).fullmatch(path) for glob in globs)

    def reached(self, changed: list[str]) -> set[str]:
        """The test files a dependency of which is among the changed paths."""
        changes = set(changed)
        touched: dict[str, bool] = {}

        def touches(dependency: str) -> bool:
            if dependency not in touched:
                touched[dependency] = (
                    any(compiled(dependency).fullmatch(path) for path in changes)
                    if WILDCARDS.intersection(dependency)
                    else dependency in changes
                )
            return touched[dependency]

        return {test for test, found in self.tests.items() if any(map(touches, found))}

    def merged(self, other: Map | None) -> Map:
        """This map, with the tests only `other` has when both were recorded at
        one commit with the same lockfiles (a run of part of the suite)."""
        if other is None or (other.commit, other.lockfiles) != (self.commit, self.lockfiles):
            return self
        return Map(
            self.commit,
            max(self.recorded, other.recorded),
            self.lockfiles,
            {**other.tests, **self.tests},
        )


class Dependencies:
    """One check's map: recording it, fetching CI's, and choosing from it."""

    def __init__(self, project: Project, name: str, settings: dict[str, Any]) -> None:
        self.project = project
        self.name = name
        self.settings = settings
        self.git = Git(project.here)
        self.folder = project.local / "dependencies"

    @property
    def path(self) -> Path:
        return self.folder / f"{self.name}.json"

    @property
    def branch(self) -> str:
        return str(self.project.configuration.get("branch"))

    def digests(self) -> dict[str, str]:
        """Each lockfile's SHA-256, empty when it is missing."""
        found = {}
        for name in self.settings.get("lockfiles") or []:
            path = self.project.here / str(name)
            found[str(name)] = (
                hashlib.sha256(path.read_bytes()).hexdigest() if path.is_file() else ""
            )
        return found

    # --- recording --------------------------------------------------------------

    def recordable(self) -> bool:
        """Whether a whole run here may write the map: the main branch's code,
        unchanged, which is what every branch compares with."""
        try:
            if self.git("status", "--porcelain", "--untracked-files=no"):
                return False
        except GitError:
            return False
        return any(
            self.git.succeeds("merge-base", "--is-ancestor", "HEAD", reference)
            for reference in (self.branch, f"origin/{self.branch}")
        )

    @contextmanager
    def recording(self) -> Iterator[dict[str, str]]:
        """The environment a whole run records in, empty when it may not
        write the map; once the run is over, the map from what it recorded."""
        if not self.recordable():
            yield {}
            return
        self.folder.mkdir(parents=True, exist_ok=True)
        directory = Path(tempfile.mkdtemp(prefix=f"{self.name}-recording-", dir=self.folder))
        environment = {DIRECTORY: str(directory), ROOT: str(self.project.here)}
        if self.settings.get("record") == "pytest":
            plugins = [os.environ.get("PYTEST_PLUGINS", ""), "nock.record"]
            environment["PYTEST_PLUGINS"] = ",".join(plugin for plugin in plugins if plugin)
            paths = [str(PACKAGE.parent), os.environ.get("PYTHONPATH", "")]
            environment["PYTHONPATH"] = os.pathsep.join(path for path in paths if path)
        try:
            yield environment
            self.keep(directory)
        finally:
            shutil.rmtree(directory, ignore_errors=True)

    def keep(self, directory: Path) -> None:
        """The map from a run's fragments: each test file's own reads, the
        session's, and what the code it reaches read once for everyone; in
        paths git tracks, directories as `dir/**`, a built program as its
        `sources`. Merged with the map there when recorded at one commit."""
        fragments = []
        for path in sorted(directory.glob("*.json")):
            try:
                fragment = json.loads(path.read_text(encoding="utf-8"))
            except (OSError, ValueError):
                continue
            if isinstance(fragment, dict) and fragment.get("format") == FORMAT:
                fragments.append(fragment)
        tests: dict[str, set[str]] = {}
        session: set[str] = set()
        edges: dict[str, set[str]] = {}
        for fragment in fragments:
            for test, paths in fragment.get("tests", {}).items():
                tests.setdefault(test, set()).update(paths)
            session.update(fragment.get("session", []))
            for source, paths in fragment.get("edges", {}).items():
                edges.setdefault(source, set()).update(paths)
        tracked = {path for path in self.git("ls-files", "-z").split("\0") if path}
        folders = {parent for path in tracked for parent in parents(path)}
        found = {
            test: sorted(
                {
                    dependency
                    for path in reached(paths | session, edges)
                    for dependency in self.normalized(path, tracked, folders)
                }
            )
            for test, paths in tests.items()
            if test in tracked
        }
        if not found:
            return
        recorded = Map(self.git.head(), time.time(), self.digests(), found)
        recorded.merged(Map.read(self.path)).write(self.path)

    def normalized(self, path: str, tracked: set[str], folders: set[str]) -> list[str]:
        sources: dict[str, Any] = self.settings.get("sources") or {}
        bare = path.rstrip("/")
        for glob, built in sources.items():
            if compiled(str(glob)).fullmatch(bare):
                return [str(source) for source in built]
        if path.endswith("/"):
            if not bare:
                return ["**"]
            return [f"{bare}/**"] if bare in folders else []
        return [path] if path in tracked else []

    # --- choosing -----------------------------------------------------------------

    def usable(self) -> Map | None:
        """The map a branch run can choose from, CI's when newer; None when
        there is none, or it is too old, was recorded with other lockfiles or
        at a commit neither the branch nor the main branch descends from (the
        test files changed between it and the branch run as well)."""
        self.fetch()
        found = Map.read(self.path)
        if found is None:
            return None
        age = float(self.project.configuration.get("checks.map_age", 7)) * DAY
        if time.time() - found.recorded > age or found.lockfiles != self.digests():
            return None
        if not any(
            self.git.succeeds("merge-base", "--is-ancestor", found.commit, reference)
            for reference in ("HEAD", self.branch, f"origin/{self.branch}")
        ):
            return None
        return found

    def select(self, changed: list[str], relevant: list[str], found: Map) -> list[str]:
        """The test files (by the check's `focus`) the changes reach: those
        whose dependencies a change touches, whatever its `paths` say; and,
        when that or a change its `paths` name makes the check run, those
        changed since the map was recorded and those it does not know."""
        focus = [str(glob) for glob in self.settings.get("focus") or []]
        listed = self.git("ls-files", "-z", "--cached", "--others", "--exclude-standard")
        present = {
            path
            for path in listed.split("\0")
            if path and matches(path, focus) and (self.project.here / path).is_file()
        }
        chosen = found.reached(changed) & present
        if not chosen and not relevant:
            return []
        drift = self.git("diff", "--name-only", "--no-renames", "-z", found.commit, "--")
        since = set(drift.split("\0"))
        chosen |= {test for test in present if test not in found.tests or test in since}
        return sorted(chosen)

    # --- CI's maps ----------------------------------------------------------------

    def fetch(self) -> None:
        """The maps of the CI workflow's latest finished run on the main
        branch, when it is newer than what was fetched last; at most once in
        `FETCH_INTERVAL`, and silently nothing without `gh` or the network."""
        workflow = self.project.configuration.get("checks.map_workflow")
        if not workflow or shutil.which("gh") is None:
            return
        state_path = self.folder / "fetched"
        try:
            state = json.loads(state_path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            state = {}
        if time.time() - float(state.get("attempted", 0)) < FETCH_INTERVAL:
            return
        state["attempted"] = time.time()
        write_atomic(state_path, json.dumps(state))
        listing = self.gh(
            "run", "list", "--workflow", str(workflow), "--branch", self.branch,
            "--limit", "20", "--json", "databaseId,headSha,status",
        )  # fmt: skip
        try:
            runs = json.loads(listing or "[]")
        except ValueError:
            return
        run = next(
            (
                run
                for run in runs
                if run.get("status") == "completed"
                and self.git.succeeds("cat-file", "-e", f"{run.get('headSha')}^{{commit}}")
            ),
            None,
        )
        if run is None or run.get("databaseId") == state.get("run"):
            return
        with tempfile.TemporaryDirectory(prefix="nock-maps-") as directory:
            downloaded = self.gh(
                "run", "download", str(run["databaseId"]), "--pattern", f"{ARTIFACT}*",
                "--dir", directory,
            )  # fmt: skip
            if downloaded is None:
                return
            maps: dict[str, Map] = {}
            for path in sorted(Path(directory).rglob("*.json")):
                found = Map.read(path)
                if found is not None:
                    maps[path.stem] = found.merged(maps.get(path.stem))
            for name, found in maps.items():
                local = Map.read(self.folder / f"{name}.json")
                if local is None or found.recorded > local.recorded:
                    found.write(self.folder / f"{name}.json")
        state["run"] = run["databaseId"]
        write_atomic(state_path, json.dumps(state))

    def gh(self, *arguments: str) -> str | None:
        try:
            result = subprocess.run(
                ["gh", *arguments],
                cwd=self.project.here,
                capture_output=True,
                text=True,
                encoding="utf-8",
                timeout=GH_DEADLINE,
            )
        except (OSError, subprocess.TimeoutExpired):
            return None
        return result.stdout if result.returncode == 0 else None


def parents(path: str) -> Iterator[str]:
    folder = os.path.dirname(path)
    while folder:
        yield folder
        folder = os.path.dirname(folder)


def reached(paths: set[str], edges: dict[str, set[str]]) -> set[str]:
    """`paths` and, on and on, what each of them read once for every caller."""
    seen: set[str] = set()
    stack = list(paths)
    while stack:
        path = stack.pop()
        if path not in seen:
            seen.add(path)
            stack += edges.get(path, ())
    return seen

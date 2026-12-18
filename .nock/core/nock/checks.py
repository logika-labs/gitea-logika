"""Checks: every test of the work, as one verdict. A check says the code is
wrong (exit 1) or the machine is (42) — never both, so the first look names the
cause. A project's checks are its configured commands (`[checks.NAME] command
= …` in `.nock/config.toml`) and its `@nock.check` functions; nock adds its own
over the toolbox and the generated files. Checks that share a `chain` run
one after another (they share a build, a lock, a cache); everything else runs
side by side.

`check` runs only the checks the branch's changes can affect (`check --all`
runs every one): the paths changed since it left the main branch, committed
or not. A check's
`paths` are globs (`**` any directories, `*` within one, a leading `!`
excludes; the last that matches wins); one without any is affected by every
change, and a change no check's `paths` or `checks.unaffected` names runs them
all. A command check's `focus` globs name the paths its command can be pointed
at: when every affecting change matches one and still exists, they are
appended to the command, so `pytest` runs only the test files changed. Its
`focus_command` is what they are appended to instead, and without `focus`
any affecting change is focused, so `vitest related --run` runs only the tests
of the files changed; with a `directory`, the paths are relative to it. A
check with `gate_only` runs only with `--all` or when named, never on the
branch's changes alone.

A check with `record` ("pytest", or "vitest" with `record.mjs` among its
setup files) keeps a map of what each of its test files depends on
(`dependencies.py`): a whole run on the main branch's code records it, and a
branch run appends the test files its changes reach (`focus` names the test
files), whether its `paths` name the changes or not — with a
`focus_command`, beside the changed paths — or runs nothing when they reach
none, and the whole command when there is no map to trust.
`check NAME -- ARGUMENTS` appends them to that one check's command, so a
suite split over machines records in parts."""

from __future__ import annotations

import os
import posixpath
import shlex
import time
from collections.abc import Iterator
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from dataclasses import dataclass, field
from enum import StrEnum
from typing import TYPE_CHECKING, Any

from nock.dependencies import Dependencies
from nock.errors import Error, ExitCode, NotFoundError, UsageError
from nock.fixtures import Call, CommandFailed, Scope
from nock.git import Git, GitError
from nock.render import CHARACTERS, PACKAGE_INTERNAL, crash
from nock.utils import lock_file, matches, unlock_file

if TYPE_CHECKING:
    from nock.project import Project

# How many check suites may run at once on this machine.
CONCURRENCY = 2


class Outcome(StrEnum):
    PASSED = "passed"
    FAILED = "failed"
    """The code is wrong."""
    BROKEN = "broken"
    """The machine is wrong: a missing tool, a hang, a timeout, a crash."""


@dataclass
class Result:
    outcome: Outcome
    problems: list[str] = field(default_factory=list)
    exit_code: int = ExitCode.SUCCESS


@dataclass
class Verdict:
    results: dict[str, Result]

    @property
    def exit_code(self) -> int:
        """1 when any check failed and none broke; the broken code otherwise."""
        for result in self.results.values():
            if result.outcome is Outcome.BROKEN:
                return result.exit_code
        if any(result.outcome is Outcome.FAILED for result in self.results.values()):
            return ExitCode.SUBJECT_FAILED
        return ExitCode.SUCCESS

    def problems(self) -> list[str]:
        """Each failing or broken check's findings, a line each, prefixed by its name."""
        lines = []
        for name, result in self.results.items():
            if result.outcome is Outcome.PASSED:
                continue
            marker = f"{name} (broken)" if result.outcome is Outcome.BROKEN else name
            for problem in result.problems or ["failed"]:
                first, *rest = problem.split("\n")
                lines.append(f"{marker}: {first}")
                lines += [f"  {line}" for line in rest]
        return lines


class Checks:
    """Every check the project has, run as one gate."""

    def __init__(self, project: Project) -> None:
        self.project = project
        # The arguments `check NAME -- ARGUMENTS` appends to that check's command.
        self.arguments: dict[str, list[str]] = {}

    def available(self) -> dict[str, str]:
        """Name → description."""
        found = {
            name: str(settings.get("description") or settings["command"])
            for name, settings in self.project.configuration.section("checks").items()
            if isinstance(settings, dict) and settings.get("command")
        }
        for name, entry in self.project.registry.checks.items():
            found[name] = entry.description
        disabled = self.project.configuration.get("checks.disabled", []) or []
        return {name: value for name, value in found.items() if name not in disabled}

    def chains(self) -> dict[str, list[str]]:
        """Chain → its checks, in the order they are configured. A check with
        no `chain` is a chain of its own."""
        chains: dict[str, list[str]] = {}
        sections = self.project.configuration.section("checks")
        for name in self.available():
            settings = sections.get(name)
            chain = settings.get("chain") if isinstance(settings, dict) else None
            chains.setdefault(str(chain or name), []).append(name)
        return chains

    def run(
        self,
        only: list[str] | None = None,
        fix: bool = False,
        changed: bool = False,
        arguments: list[str] | None = None,
    ) -> Verdict:
        """The checks named (a chain's name stands for its checks), or all of
        them: each chain's checks one after another, the chains side by side;
        with `changed`, only those the branch's changes can affect; with
        `arguments`, appended to the one command check named."""
        available = self.available()
        chains = self.chains()
        missing = [name for name in only or [] if name not in available and name not in chains]
        if missing:
            named = [name for name in chains if name not in available]
            raise NotFoundError(
                f"no check named {', '.join(missing)}; there are: {', '.join(available)}"
                + (f"; chains: {', '.join(named)}" if named else "")
            )
        chosen = {
            name
            for item in only or list(available)
            for name in (chains[item] if item in chains and item not in available else [item])
        }
        focus: dict[str, list[str]] = {}
        if arguments:
            sections = self.project.configuration.section("checks")
            named = only or []
            if len(named) != 1 or not isinstance(sections.get(named[0]), dict):
                raise UsageError("arguments go to one command check, named alone")
            self.arguments = {named[0]: arguments}
        if changed:
            chosen -= self.gate_only()
            paths = self.changed_paths()
            if paths is not None:
                chosen, focus = self.affected(chosen, paths)
        plan = [[name for name in chain if name in chosen] for chain in chains.values()]
        plan = [chain for chain in plan if chain]
        if not plan:
            return Verdict({})
        results: dict[str, Result] = {}
        whole = not changed or arguments is not None
        with self.slot(), ThreadPoolExecutor(max_workers=len(plan)) as pool:
            for finished in pool.map(lambda chain: self.run_chain(chain, fix, focus, whole), plan):
                results.update(finished)
        return Verdict({name: results[name] for name in available if name in results})

    def changed_paths(self) -> list[str] | None:
        """The paths changed since the branch left the main branch: committed,
        staged, unstaged and untracked; None when there is no main branch to
        compare with, which stands for everything."""
        git = Git(self.project.here)
        try:
            base = git("merge-base", "HEAD", str(self.project.configuration.get("branch")))
            tracked = git("diff", "--name-only", "--no-renames", base, "--")
            untracked = git("ls-files", "--others", "--exclude-standard")
        except GitError:
            return None
        return sorted({line for line in [*tracked.splitlines(), *untracked.splitlines()] if line})

    def gate_only(self) -> set[str]:
        """The checks that run only with `--all` or when named."""
        return {
            name
            for name, settings in self.project.configuration.section("checks").items()
            if isinstance(settings, dict) and settings.get("gate_only")
        }

    def affected(
        self, chosen: set[str], changed: list[str]
    ) -> tuple[set[str], dict[str, list[str]]]:
        """Of the checks chosen, those the changed paths can affect, and for
        each focused one whose affecting paths all fit its `focus` (any, with
        only a `focus_command`) and still exist, those paths; for each
        recording one with a map to trust, the test files it chooses."""
        sections = self.project.configuration.section("checks")
        declared = {name: self.paths_of(name) for name in self.available()}
        unaffected = list(self.project.configuration.get("checks.unaffected", []) or [])
        maps = {
            name: (dependencies, dependencies.usable())
            for name in chosen
            if isinstance(settings := sections.get(name), dict) and settings.get("record")
            for dependencies in [Dependencies(self.project, name, settings)]
        }
        mapped = {
            path for _, found in maps.values() if found for path in changed if found.reached([path])
        }
        if any(
            not matches(path, unaffected)
            and path not in mapped
            and not any(matches(path, globs) for globs in declared.values() if globs)
            for path in changed
        ):
            return chosen, {}
        selected: set[str] = set()
        focus: dict[str, list[str]] = {}
        for name in chosen:
            globs = declared.get(name, [])
            relevant = [path for path in changed if not globs or matches(path, globs)]
            settings = sections.get(name)
            settings = settings if isinstance(settings, dict) else {}
            if name in maps:
                dependencies, found = maps[name]
                if found is None:
                    if relevant:
                        selected.add(name)
                    continue
                tests = dependencies.select(changed, relevant, found)
                if tests and settings.get("focus_command"):
                    tests += [
                        path
                        for path in relevant
                        if path not in tests and (self.project.here / path).exists()
                    ]
                if tests:
                    selected.add(name)
                    focus[name] = tests
                continue
            if not relevant:
                continue
            selected.add(name)
            targets = list(settings.get("focus") or [])
            if not targets and not settings.get("focus_command"):
                continue
            if all(
                (not targets or matches(path, targets)) and (self.project.here / path).exists()
                for path in relevant
            ):
                focus[name] = relevant
        return selected, focus

    def paths_of(self, name: str) -> list[str]:
        settings = self.project.configuration.section("checks").get(name)
        if isinstance(settings, dict) and "paths" in settings:
            return [str(glob) for glob in settings["paths"]]
        entry = self.project.registry.checks.get(name)
        return list(entry.paths) if entry is not None else []

    def run_chain(
        self, chain: list[str], fix: bool, focus: dict[str, list[str]], whole: bool = True
    ) -> dict[str, Result]:
        return {name: self.run_one(name, fix, focus.get(name), whole) for name in chain}

    def run_one(
        self, name: str, fix: bool, focus: list[str] | None = None, whole: bool = True
    ) -> Result:
        settings = self.project.configuration.section("checks").get(name)
        registry = self.project.registry
        values = {"project": self.project, "call": Call(None, f"check {name}"), "fix": fix}
        try:
            with Scope(registry, values) as scope:
                if isinstance(settings, dict) and settings.get("command"):
                    settings = {**settings, "arguments": self.arguments.get(name, [])}
                    if not (whole and settings.get("record")):
                        return self.run_command(scope, settings, fix, focus)
                    with Dependencies(self.project, name, settings).recording() as environment:
                        return self.run_command(scope, settings, fix, focus, environment)
                found = scope.call(registry.checks[name].function)
        except CommandFailed as failure:
            return Result(Outcome.FAILED, [str(failure.value)], ExitCode.SUBJECT_FAILED)
        except Error as error:
            if error.exit_code == ExitCode.SUBJECT_FAILED:
                return Result(Outcome.FAILED, [str(error)], ExitCode.SUBJECT_FAILED)
            return Result(Outcome.BROKEN, [str(error)], error.exit_code)
        except Exception as error:
            return Result(
                Outcome.BROKEN,
                [f"the check crashed — {crash(error, PACKAGE_INTERNAL)}"],
                ExitCode.INTERNAL,
            )
        problems = (
            [str(item) for item in found]
            if isinstance(found, (list, tuple))
            else ([] if not found else [str(found)])
        )
        if problems:
            return Result(Outcome.FAILED, problems, ExitCode.SUBJECT_FAILED)
        return Result(Outcome.PASSED)

    def run_command(
        self,
        scope: Scope,
        settings: dict[str, Any],
        fix: bool,
        focus: list[str] | None = None,
        environment: dict[str, str] | None = None,
    ) -> Result:
        """A configured command, or its `focus_command`, pointed at `focus`
        when given (relative to its `directory`): exit 0 passes,
        any of its failure codes (default 1) fails, anything else is the
        machine."""
        sh = scope.get("sh")
        directory = settings.get("directory")
        bounds = {
            "deadline": float(settings["deadline"]) if "deadline" in settings else None,
            "silence": float(settings["silence"]) if "silence" in settings else None,
        }
        command = settings["command"]
        if focus:
            command = settings.get("focus_command") or command
            if directory:
                focus = [posixpath.relpath(path, directory) for path in focus]
            command = (
                f"{command} {shlex.join(focus)}" if isinstance(command, str) else [*command, *focus]
            )
        extra = list(settings.get("arguments") or [])
        if extra:
            command = (
                f"{command} {shlex.join(extra)}" if isinstance(command, str) else [*command, *extra]
            )
        if fix and settings.get("fix"):
            sh(settings["fix"], check=False, directory=directory, **bounds)
        output = sh(
            command, check=False, directory=directory, environment=environment or None, **bounds
        )
        if output.ok:
            return Result(Outcome.PASSED)
        characters = CHARACTERS // 2
        if output.code in (settings.get("failure_codes") or [1]):
            evidence = output.excerpt(characters) if output.text.strip() else ""
            return Result(
                Outcome.FAILED,
                [evidence or f"exited {output.code}, printing nothing"],
                ExitCode.SUBJECT_FAILED,
            )
        code = (
            output.code
            if output.code in (ExitCode.TIMED_OUT, ExitCode.HUNG)
            else ExitCode.PRECONDITIONS
        )
        return Result(
            Outcome.BROKEN,
            [f"exited {output.code} — the machine, not the code:\n{output.excerpt(characters)}"],
            code,
        )

    @contextmanager
    def slot(self) -> Iterator[None]:
        """One of `CONCURRENCY` machine-wide slots, so parallel callers
        do not run their suites all at once and slow each other to a crawl."""
        capacity = CONCURRENCY
        directory = self.project.local / "locks"
        directory.mkdir(parents=True, exist_ok=True)
        while True:
            for index in range(capacity):
                handle = (directory / f"check-slot-{index}.lock").open("a", encoding="utf-8")
                try:
                    lock_file(handle, wait=False)
                except BlockingIOError:
                    handle.close()
                    continue
                try:
                    yield
                finally:
                    unlock_file(handle)
                    handle.close()
                return
            time.sleep(1 + (os.getpid() % 7) / 10)

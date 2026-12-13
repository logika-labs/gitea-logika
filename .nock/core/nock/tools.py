"""The toolbox: what the decorators register, and the registry that loads it —
nock's own built-ins first, then every module in the project's `.nock/tools/`
(a subdirectory, like `archive/`, is not loaded). A tool is live on the next
call; there is nothing to register by hand."""

from __future__ import annotations

import importlib.util
import inspect
import re
import sys
import traceback
from collections.abc import Callable
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any

from nock.commands import Command, command_name
from nock.configuration import Confirm
from nock.errors import PreconditionError
from nock.harnesses import Event

if TYPE_CHECKING:
    from nock.project import Project

BUILT_IN_SOURCE = "nock"
# What the toolbox says of a `confirm=True` command, by `permissions.confirm`.
CONFIRM_NOTES = {
    Confirm.ASK: " (asks the owner)",
    Confirm.ALLOW: " (only when the owner's request calls for it)",
}


@dataclass
class Tool:
    """A command and where it came from."""

    command: Command
    source: str
    cache: list[str] = field(default_factory=list)
    pinned: bool = False
    confirm: bool = False
    """An agent's call waits on the owner's word."""


@dataclass
class Check:
    name: str
    function: Callable[..., Any]
    description: str
    source: str
    paths: tuple[str, ...] = ()
    """The paths whose change can affect it, by which `check` chooses; none is any."""


@dataclass
class Hook:
    event: Event
    function: Callable[..., Any]
    name: str
    source: str


@dataclass
class Fixture:
    name: str
    function: Callable[..., Any]
    source: str


@dataclass
class Pending:
    """What the decorators collected, before a registry claims it."""

    tools: list[Tool] = field(default_factory=list)
    checks: list[Check] = field(default_factory=list)
    hooks: list[Hook] = field(default_factory=list)
    fixtures: list[Fixture] = field(default_factory=list)

    def take(self) -> Pending:
        taken = Pending(self.tools, self.checks, self.hooks, self.fixtures)
        self.tools, self.checks, self.hooks, self.fixtures = [], [], [], []
        return taken


PENDING = Pending()
# The source decorators stamp while a module is being imported.
CURRENT_SOURCE = [BUILT_IN_SOURCE]
BUILT_IN: list[Pending] = []


def summary_of(function: Callable[..., Any]) -> str:
    """A docstring's first sentence."""
    paragraph = (inspect.getdoc(function) or "").split("\n\n")[0].replace("\n", " ")
    sentence = re.split(r"(?<=[.!?])\s", paragraph, maxsplit=1)[0]
    return sentence.removesuffix(".")


def command(
    function: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    group: str | None = None,
    cache: str | list[str] | None = None,
    examples: list[str] | None = None,
    pinned: bool = False,
    confirm: bool = False,
    rest: str | None = None,
    epilog: str | None = None,
) -> Any:
    """Make a function a command: `.nock/nock NAME` (or `.nock/nock GROUP NAME`).
    Its signature is its command line (see `nock.commands`), its docstring
    its help, and what it returns is printed as compactly as the shape allows
    (see `nock.render`).

    - `cache`: globs of the files its result depends on — called again with
      the same arguments while those files are unchanged, it replays the last
      result instead of running.
    - `examples`: argument strings that show how to call it; `--help` lists
      them and `nock check` runs each, so they cannot go stale (a `confirm`
      tool's it only parses against its arguments: never runs them).
    - `pinned`: reflection keeps it however rarely it is used.
    - `confirm`: it acts on the world in a way only the owner may set off (a
      deploy, a release, a payment): Claude Code asks the owner before an
      agent's call runs it (`nock init` wires the rule; with
      `permissions.confirm = "allow"` it is allowed, for when the owner's
      request calls for it), and the toolbox says so. The owner typing it is
      their word."""

    def decorate(target: Callable[..., Any]) -> Callable[..., Any]:
        globs = cache.split() if isinstance(cache, str) else list(cache or [])
        built = Command(
            target,
            name or command_name(target),
            group=group,
            rest=rest,
            epilog=epilog,
            examples=list(examples or []),
            cached=bool(globs),
        )
        PENDING.tools.append(Tool(built, CURRENT_SOURCE[-1], globs, pinned, confirm))
        return target

    return decorate(function) if function is not None else decorate


def check(
    function: Callable[..., Any] | None = None,
    *,
    name: str | None = None,
    paths: list[str] | None = None,
) -> Any:
    """Make a function a check: `nock check` runs it, and so does reflection
    before it lands anything. It asks for fixtures by parameter name and
    returns its problems — strings, or `nock.Problem`s — and nothing when
    there are none. Raising `nock.PreconditionError` says the machine, not the
    code, is wrong. `paths` are the globs whose change can affect it, for
    `check` without `--all` (`paths` in its `[checks.NAME]` overrides them)."""

    def decorate(target: Callable[..., Any]) -> Callable[..., Any]:
        PENDING.checks.append(
            Check(
                name or command_name(target),
                target,
                summary_of(target),
                CURRENT_SOURCE[-1],
                tuple(paths or ()),
            )
        )
        return target

    return decorate(function) if function is not None else decorate


def hook(event: str) -> Callable[[Callable[..., Any]], Callable[..., Any]]:
    """React to a Claude Code event (`session-start`, `prompt`, `after-tool`,
    `tool-failed`, `stop`, `session-end`). The hook asks for fixtures by name,
    `payload` among them (the event's JSON); text it returns is added to what
    the agent reads, and raising `nock.Block` at `stop` refuses the stop."""
    resolved = Event(event)

    def decorate(function: Callable[..., Any]) -> Callable[..., Any]:
        PENDING.hooks.append(Hook(resolved, function, function.__name__, CURRENT_SOURCE[-1]))
        return function

    return decorate


def fixture(function: Callable[..., Any] | None = None, *, name: str | None = None) -> Any:
    """Make a function a fixture: any command, check or hook with a
    parameter of this name receives what it returns. A fixture may ask for
    other fixtures, and may `yield` its value to clean up after the call."""

    def decorate(target: Callable[..., Any]) -> Callable[..., Any]:
        PENDING.fixtures.append(Fixture(name or target.__name__, target, CURRENT_SOURCE[-1]))
        return target

    return decorate(function) if function is not None else decorate


class Registry:
    """Every tool, check, hook and fixture, built-in or the project's."""

    def __init__(self) -> None:
        self.tools: list[Tool] = []
        self.checks: dict[str, Check] = {}
        self.hooks: list[Hook] = []
        self.fixtures: dict[str, Fixture] = {}
        self.failures: list[str] = []

    @classmethod
    def load(cls, project: Project | None) -> Registry:
        registry = cls()
        registry.adopt(built_in())
        if project is not None:
            stamp = project.tools_stamp()
            for path in sorted(project.code_path("tools").glob("*.py")):
                registry.import_module(path, project)
            if not registry.failures:
                project.record_hook_events(stamp, {str(entry.event) for entry in registry.hooks})
        names = registry.fixture_names()
        for tool in registry.tools:
            tool.command.fixtures = names
        return registry

    def adopt(self, pending: Pending) -> None:
        for tool in pending.tools:
            try:
                tool.command.parameters()
            except Exception as error:
                # Annotations are evaluated lazily (3.14): a bad one surfaces here, not at import.
                self.failures.append(
                    f"{tool.source}: `{tool.command.path}`'s signature cannot be read: {type(error).__name__}: {error}"
                )
                continue
            clash = self.tool(tool.command.path)
            if clash is not None:
                self.failures.append(
                    f"{tool.source}: `{tool.command.path}` is already defined in {clash.source}"
                )
                continue
            self.tools.append(tool)
        for check in pending.checks:
            self.checks[check.name] = check
        self.hooks += pending.hooks
        for entry in pending.fixtures:
            existing = self.fixtures.get(entry.name)
            if existing is not None and existing.source == BUILT_IN_SOURCE:
                self.failures.append(
                    f"{entry.source}: fixture `{entry.name}` is built in and cannot be replaced"
                )
                continue
            self.fixtures[entry.name] = entry

    def import_module(self, path: Path, project: Project) -> None:
        name = f"nock_tools.{path.stem}"
        source = (
            path.relative_to(project.here).as_posix()
            if path.is_relative_to(project.here)
            else str(path)
        )
        CURRENT_SOURCE.append(source)
        try:
            specification = importlib.util.spec_from_file_location(name, path)
            if specification is None or specification.loader is None:
                raise PreconditionError(f"cannot import {path}")
            module = importlib.util.module_from_spec(specification)
            sys.modules[name] = module
            specification.loader.exec_module(module)
        except Exception as error:
            PENDING.take()
            frames = [
                frame
                for frame in traceback.extract_tb(error.__traceback__)
                if frame.filename == str(path)
            ]
            where = f":{frames[-1].lineno}" if frames else ""
            self.failures.append(f"{source}{where}: {type(error).__name__}: {error}")
            return
        finally:
            CURRENT_SOURCE.pop()
        self.adopt(PENDING.take())

    def tool(self, path: str) -> Tool | None:
        return next((tool for tool in self.tools if tool.command.path == path), None)

    def fixture_names(self) -> frozenset[str]:
        return frozenset({*self.fixtures, "project", "payload", "call"})

    def hooks_for(self, event: Event) -> list[Hook]:
        return [entry for entry in self.hooks if entry.event is event]

    def project_tools(self) -> list[Tool]:
        return [tool for tool in self.tools if tool.source != BUILT_IN_SOURCE]


def built_in() -> Pending:
    """nock's own tools. Their modules import this one for the decorators, so
    they are imported here, once, rather than at the top — a genuine cycle."""
    if not BUILT_IN:
        import nock.builtin
        import nock.fixtures  # noqa: F401

        BUILT_IN.append(PENDING.take())
    return BUILT_IN[0]

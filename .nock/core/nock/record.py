"""What each test file depends on, recorded while it runs: a pytest plugin
(`PYTEST_PLUGINS=nock.record`) that, when `NOCK_RECORD` names a directory,
writes there one fragment per process. For each test file it holds the files
of the repository (`NOCK_RECORD_ROOT`) its tests and their fixtures opened,
the directories they listed (`dir/`), the programs they ran and the paths on
their command lines, and the Python they executed and what it imports by name
(the code a test file runs, not all it could reach); beside them,
what the whole session read, and what module bodies and cached functions
read (`edges`), which a later test reaches through the code without reading
again. `dependencies.Dependencies` builds the map from the fragments. pytest
loads it in the project's own Python, so it needs nothing beyond pytest and
the standard library."""

from __future__ import annotations

import ast
import json
import os
import re
import shlex
import shutil
import sys
import threading
import uuid
from collections.abc import Generator, Iterable
from types import CodeType, FrameType
from typing import Any

import pytest

from nock.dependencies import DIRECTORY, FORMAT, ROOT

# Directories whose files are never the project's own: installed packages, git's.
OUTSIDE = frozenset({".git", ".venv", "node_modules", "site-packages"})
COMPILED = re.compile(r"(?:(.*)/)?__pycache__/([^/.]+)\.[^/]*\.pyc")
IMPORT_SYSTEM = "<frozen importlib"
SHELLS = frozenset({"sh", "bash", "zsh", "dash"})
# Free tool ids of `sys.monitoring` (0-2 and 5 are the debugger's, coverage's, the profiler's and the optimizer's).
TOOLS = (3, 4)


class Recorder:
    """One process's record: what each test file, each fixture set up once for
    many, and the session around them depended on."""

    def __init__(self, root: str, directory: str) -> None:
        self.root = os.path.abspath(root)
        self.directory = directory
        self.own = os.path.abspath(__file__)
        self.lock = threading.RLock()
        self.current: str | None = None
        self.restarted: str | None = None
        self.fixtures: list[int] = []
        self.tests: dict[str, set[str]] = {}
        self.buckets: dict[int, set[str]] = {}
        self.session: set[str] = set()
        self.edges: dict[str, set[str]] = {}
        self.files: dict[str, str | None] = {}
        self.imports: dict[str, set[str]] = {}
        self.located: dict[str, str | None] = {}
        self.tool: int | None = None
        self.writing = False

    # --- watching -----------------------------------------------------------

    def start(self) -> None:
        sys.addaudithook(self.audit)
        monitoring = sys.monitoring
        for tool in TOOLS:
            try:
                monitoring.use_tool_id(tool, "nock")
            except ValueError:
                continue
            self.tool = tool
            monitoring.register_callback(tool, monitoring.events.PY_START, self.started)
            monitoring.set_events(tool, monitoring.events.PY_START)
            break

    def enter(self, test: str | None) -> None:
        """What runs from now on is `test`'s (None: the session's). Code already
        seen runs unseen until another test file starts, which sees it again."""
        with self.lock:
            self.current = test
            if test is not None and test != self.restarted:
                self.restarted = test
                if self.tool is not None:
                    sys.monitoring.restart_events()

    def started(self, code: CodeType, offset: int) -> object:
        path = self.file(code.co_filename)
        if path is not None:
            self.add(path)
        return sys.monitoring.DISABLE

    def audit(self, event: str, arguments: tuple[Any, ...]) -> None:
        if self.writing:
            return
        try:
            if event == "open":
                path, mode, flags = arguments
                if not writes(mode, flags):
                    self.saw(path, directory=False)
            elif event in ("os.listdir", "os.scandir"):
                self.saw(arguments[0] if arguments and arguments[0] is not None else ".", True)
            elif event in ("glob.glob", "glob.glob/2"):
                base = arguments[2] if event == "glob.glob/2" and arguments[2] else ""
                self.saw(
                    os.path.join(fspath(base) or "", static_prefix(fspath(arguments[0]))), True
                )
            elif event == "subprocess.Popen":
                executable, argv, cwd, environment = arguments
                self.ran(executable, argv, cwd, environment)
            elif event in ("os.exec", "os.posix_spawn"):
                self.ran(arguments[0], arguments[1], None, arguments[2])
        except Exception:
            pass

    def saw(self, path: Any, directory: bool, cwd: str | None = None) -> None:
        """A read of `path` by the project's code (a read only nock's or the
        tools' own code makes, such as pytest collecting, is not the test's)."""
        text = fspath(path)
        if text is None:
            return
        relative = self.relative(os.path.join(cwd or os.getcwd(), text))
        if relative is None:
            return
        sources = self.readers()
        if sources is None:
            return
        key = f"{relative}/" if directory else relative
        with self.lock:
            self.add(key)
            for source in sources:
                self.edges.setdefault(source, set()).add(key)

    def add(self, key: str) -> None:
        with self.lock:
            target = self.tests.setdefault(self.current, set()) if self.current else self.session
            target.add(key)
            for fixture in self.fixtures:
                self.buckets.setdefault(fixture, set()).add(key)

    def readers(self) -> list[str] | None:
        """The project's files on the stack that keep what they read for later
        callers — a module's body, a cached function — or None when no frame
        of the project's is on it at all, or the import system reads for
        itself (a package's listing, a module's file), which the imports and
        the code executed account for."""
        frame: FrameType | None = sys._getframe(1)
        found = False
        sources: list[str] = []
        while frame is not None:
            code = frame.f_code
            path = self.file(code.co_filename)
            if path is not None:
                found = True
                if code.co_name == "<module>" or cached(frame):
                    sources.append(path)
            elif not found and code.co_filename.startswith(IMPORT_SYSTEM):
                return None
            frame = frame.f_back
        return sources if found else None

    def ran(self, executable: Any, argv: Any, cwd: Any, environment: Any) -> None:
        """A program started: it (`program:NAME` when it is not the project's
        own file, a shell's command too), and every path of the project's its
        command line names (a script, a data file, `-m module`)."""
        words: list[str] = []
        for word in [argv] if isinstance(argv, (str, bytes, os.PathLike)) else list(argv or []):
            text = fspath(word)
            if text is None:
                continue
            try:
                words += shlex.split(text) if any(c.isspace() for c in text) else [text]
            except ValueError:
                words.append(text)
        if not words or self.readers() is None:
            return
        directory = fspath(cwd) or os.getcwd()
        search = environment.get("PATH") if isinstance(environment, dict) else None
        programs = [fspath(executable) or words[0]]
        if os.path.basename(programs[0]) in SHELLS and words[1:2] == ["-c"] and len(words) > 2:
            programs.append(words[2])
        for program in programs:
            found = program if os.sep in program else shutil.which(program, path=search)
            relative = self.relative(os.path.join(directory, found)) if found else None
            if relative is not None:
                self.saw(relative, False, self.root)
            else:
                self.add(f"program:{os.path.basename(program)}")
        for index, word in enumerate(words[1:], start=1):
            if words[index - 1] == "-m":
                module = self.locate(word)
                if module is not None:
                    self.add(module)
            elif os.path.exists(os.path.join(directory, word)):
                self.saw(word, os.path.isdir(os.path.join(directory, word)), directory)

    # --- the project's files --------------------------------------------------

    def relative(self, path: str) -> str | None:
        """`path` relative to the root, a compiled module as its source, or
        None when it is outside the project or in what it installs."""
        absolute = os.path.abspath(path)
        if absolute == self.root:
            return ""
        if not absolute.startswith(self.root + os.sep) or absolute == self.own:
            return None
        relative = absolute[len(self.root) + 1 :].replace(os.sep, "/")
        if OUTSIDE.intersection(relative.split("/")):
            return None
        compiled = COMPILED.fullmatch(relative)
        if compiled:
            folder, name = compiled.groups()
            relative = f"{folder}/{name}.py" if folder else f"{name}.py"
        return relative

    def file(self, filename: str) -> str | None:
        """A code object's file, relative, when it is the project's."""
        try:
            return self.files[filename]
        except KeyError:
            found = self.relative(filename) if os.path.isabs(filename) else None
            self.files[filename] = found
            return found

    def locate(self, name: str) -> str | None:
        """The project's file of module `name`, without importing anything."""
        if name in self.located:
            return self.located[name]
        found = None
        module = sys.modules.get(name)
        if module is not None:
            filename = getattr(module, "__file__", None)
            found = self.relative(filename) if filename else None
        else:
            for entry in sys.path:
                base = os.path.join(entry or os.getcwd(), *name.split("."))
                for candidate in (f"{base}.py", os.path.join(base, "__init__.py")):
                    if os.path.isfile(candidate):
                        found = self.relative(candidate)
                        break
                else:
                    continue
                break
        self.located[name] = found
        return found

    def imported(self, path: str) -> set[str]:
        """The project's modules `path` imports by name, its packages' too."""
        if path in self.imports:
            return self.imports[path]
        found: set[str] = set()
        self.imports[path] = found
        try:
            tree = ast.parse(open(os.path.join(self.root, path), "rb").read())  # noqa: SIM115
        except (OSError, SyntaxError, ValueError):
            return found
        for node in ast.walk(tree):
            names: list[str] = []
            if isinstance(node, ast.Import):
                names = [alias.name for alias in node.names]
            elif isinstance(node, ast.ImportFrom) and node.level == 0 and node.module:
                names = [node.module, *(f"{node.module}.{alias.name}" for alias in node.names)]
            elif isinstance(node, ast.ImportFrom):
                found |= self.relatively(path, node)
                continue
            for name in names:
                parts = name.split(".")
                for depth in range(1, len(parts) + 1):
                    located = self.locate(".".join(parts[:depth]))
                    if located is not None:
                        found.add(located)
        return found

    def relatively(self, path: str, node: ast.ImportFrom) -> set[str]:
        folder = os.path.dirname(os.path.join(self.root, path))
        for _ in range(node.level - 1):
            folder = os.path.dirname(folder)
        package = os.path.join(folder, *(node.module or "").split(".")) if node.module else folder
        candidates = [
            os.path.join(folder, "__init__.py"),
            f"{package}.py",
            os.path.join(package, "__init__.py"),
            *(os.path.join(package, f"{alias.name}.py") for alias in node.names),
            *(os.path.join(package, alias.name, "__init__.py") for alias in node.names),
        ]
        return {
            relative
            for candidate in candidates
            if os.path.isfile(candidate) and (relative := self.relative(candidate)) is not None
        }

    def named(self, paths: Iterable[str]) -> set[str]:
        """`paths` and the project's modules the Python among them imports by
        name: a module whose code never ran still gives its constants and
        registries to the code that did."""
        found = set(paths)
        for path in list(found):
            if path.endswith(".py"):
                found |= self.imported(path)
        return found

    def conftests(self, test: str) -> list[str]:
        found = []
        folder = os.path.dirname(test)
        while True:
            candidate = f"{folder}/conftest.py" if folder else "conftest.py"
            if os.path.isfile(os.path.join(self.root, candidate)):
                found.append(candidate)
            if not folder:
                return found
            folder = os.path.dirname(folder)

    # --- the fragment ---------------------------------------------------------

    def fixtures_of(self, item: Any) -> None:
        """A test's fixtures set up once for many: what they read when they
        were set up, and where they are defined, are the test's too."""
        test = self.current
        info = getattr(item, "_fixtureinfo", None)
        if test is None or info is None:
            return
        with self.lock:
            for definitions in info.name2fixturedefs.values():
                for definition in definitions:
                    self.tests.setdefault(test, set()).update(self.buckets.get(id(definition), ()))
                    code = getattr(getattr(definition, "func", None), "__code__", None)
                    path = self.file(code.co_filename) if code is not None else None
                    if path is not None:
                        self.tests[test].add(path)

    def write(self) -> None:
        if self.tool is not None:
            sys.monitoring.set_events(self.tool, 0)
            sys.monitoring.free_tool_id(self.tool)
            self.tool = None
        with self.lock:
            self.writing = True
            # Code the session ran (conftests importing, plugins) is each test's through its
            # conftests' imports, not every test's.
            session = {path for path in self.session if not path.endswith(".py")}
            tests = {
                test: sorted(self.named([*paths, test, *self.conftests(test)]))
                for test, paths in self.tests.items()
            }
            edges = {source: sorted(paths) for source, paths in self.edges.items()}
        fragment = {"format": FORMAT, "tests": tests, "session": sorted(session), "edges": edges}
        os.makedirs(self.directory, exist_ok=True)
        path = os.path.join(self.directory, f"{os.getpid()}-{uuid.uuid4().hex}.json")
        with open(path + ".partial", "w", encoding="utf-8") as handle:
            json.dump(fragment, handle)
        os.replace(path + ".partial", path)


def writes(mode: Any, flags: Any) -> bool:
    """Whether an open is for writing only, which no test depends on."""
    if isinstance(mode, str):
        return "r" not in mode and "+" not in mode
    if isinstance(flags, int):
        return flags & os.O_ACCMODE == os.O_WRONLY
    return False


def fspath(value: Any) -> str | None:
    try:
        text = os.fspath(value)
    except TypeError:
        return None
    return os.fsdecode(text)


def static_prefix(pattern: str | None) -> str:
    """The directory a glob pattern searches, before its first wildcard."""
    parts = []
    for part in (pattern or "").split("/"):
        if any(character in part for character in "*?["):
            break
        parts.append(part)
    else:
        parts = parts[:-1]
    return "/".join(parts) or "."


def cached(frame: FrameType) -> bool:
    """Whether the frame runs a function `functools.cache` keeps the result
    of, so later callers get what it read without reading."""
    function = frame.f_globals.get(frame.f_code.co_name)
    wrapped = getattr(function, "__wrapped__", None)
    return hasattr(function, "cache_info") and getattr(wrapped, "__code__", None) is frame.f_code


RECORDER: Recorder | None = None


def pytest_configure(config: pytest.Config) -> None:
    global RECORDER
    directory, root = os.environ.get(DIRECTORY), os.environ.get(ROOT)
    if directory and root and RECORDER is None:
        RECORDER = Recorder(root, directory)
        RECORDER.start()


def pytest_collectstart(collector: pytest.Collector) -> None:
    if RECORDER is not None:
        path = str(getattr(collector, "path", ""))
        RECORDER.enter(RECORDER.relative(path) if path.endswith(".py") else None)


def pytest_collectreport(report: pytest.CollectReport) -> None:
    if RECORDER is not None:
        RECORDER.enter(None)


@pytest.hookimpl(wrapper=True)
def pytest_runtest_protocol(
    item: pytest.Item, nextitem: pytest.Item | None
) -> Generator[None, Any, Any]:
    if RECORDER is None:
        return (yield)
    RECORDER.enter(RECORDER.relative(str(item.path)))
    try:
        return (yield)
    finally:
        RECORDER.fixtures_of(item)
        RECORDER.enter(None)


@pytest.hookimpl(wrapper=True)
def pytest_fixture_setup(
    fixturedef: pytest.FixtureDef[Any], request: Any
) -> Generator[None, Any, Any]:
    if RECORDER is None or fixturedef.scope == "function":
        return (yield)
    with RECORDER.lock:
        RECORDER.fixtures.append(id(fixturedef))
    try:
        return (yield)
    finally:
        with RECORDER.lock:
            RECORDER.fixtures.remove(id(fixturedef))


def pytest_sessionfinish(session: pytest.Session) -> None:
    if RECORDER is not None:
        RECORDER.write()

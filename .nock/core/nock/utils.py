"""The plumbing every module shares: time, atomic files, file locks, JSON, slugs and globs."""

from __future__ import annotations

import functools
import importlib.util
import json
import os
import re
import shutil
import sys
import time
from datetime import UTC, datetime
from pathlib import Path
from typing import IO, Any

from nock.errors import PreconditionError, UsageError

SLUG_CHARACTER = re.compile(r"[^a-z0-9]+")
PACKAGE = Path(__file__).parent
# Tries at replacing a file another process holds open, a twentieth of a second apart.
REPLACE_ATTEMPTS = 40

if sys.platform == "win32":
    import msvcrt

    def lock_file(handle: IO[str], wait: bool) -> None:
        """Take the exclusive lock on the open file `handle`, which the OS
        releases when the process dies; BlockingIOError when another holds it
        and `wait` is false. Windows has no whole-file lock: every taker locks
        the first byte."""
        handle.seek(0)
        mode = msvcrt.LK_LOCK if wait else msvcrt.LK_NBLCK
        while True:
            try:
                msvcrt.locking(handle.fileno(), mode, 1)
                return
            except OSError:
                # LK_LOCK gives up after ten seconds; waiting means until it is free.
                if not wait:
                    raise BlockingIOError(f"{handle.name} is locked") from None

    def unlock_file(handle: IO[str]) -> None:
        handle.seek(0)
        msvcrt.locking(handle.fileno(), msvcrt.LK_UNLCK, 1)

else:
    import fcntl

    def lock_file(handle: IO[str], wait: bool) -> None:
        """Take the exclusive lock on the open file `handle`, which the OS
        releases when the process dies; BlockingIOError when another holds it
        and `wait` is false."""
        fcntl.flock(handle, fcntl.LOCK_EX | (0 if wait else fcntl.LOCK_NB))

    def unlock_file(handle: IO[str]) -> None:
        fcntl.flock(handle, fcntl.LOCK_UN)


def now() -> str:
    """The current moment as an ISO-8601 UTC timestamp, to the second."""
    return datetime.now(UTC).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def parse_moment(text: str | None) -> datetime | None:
    if not text:
        return None
    try:
        moment = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None
    return moment if moment.tzinfo else moment.replace(tzinfo=UTC)


def slug(text: str, limit: int = 48) -> str:
    """A lowercase, hyphenated, filesystem-safe name for `text`."""
    return SLUG_CHARACTER.sub("-", text.lower()).strip("-")[:limit].strip("-") or "untitled"


def write_atomic(path: Path, text: str | bytes) -> None:
    """Replace `path` so that a reader never sees half a file; text is written
    as UTF-8 with its line endings as given, on every platform."""
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(f".{path.name}.{os.getpid()}.tmp")
    temporary.write_bytes(text if isinstance(text, bytes) else text.encode())
    for attempt in range(REPLACE_ATTEMPTS):
        try:
            temporary.replace(path)
            return
        except PermissionError:
            # Windows refuses to replace a file another process has open, for as long as it does.
            if sys.platform != "win32" or attempt == REPLACE_ATTEMPTS - 1:
                raise
            time.sleep(0.05)


def read_json(path: Path) -> Any:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError:
        raise
    except (json.JSONDecodeError, OSError) as error:
        raise PreconditionError(f"{path} is not readable JSON: {error}") from error


def write_json(path: Path, value: Any) -> None:
    write_atomic(path, json.dumps(value, indent=2, ensure_ascii=False) + "\n")


def payload(argument: str | None, stdin_text: str | None = None) -> Any:
    """A record passed on the command line: inline JSON, a path to a file
    holding it, or — when the argument is omitted — JSON on stdin."""
    if argument is None:
        if stdin_text is None or not stdin_text.strip():
            raise UsageError("expected a JSON argument, a path to a JSON file, or JSON on stdin")
        text = stdin_text
    elif not argument.lstrip().startswith(("{", "[")) and Path(argument).is_file():
        text = Path(argument).read_text(encoding="utf-8")
    else:
        text = argument
    try:
        return json.loads(text)
    except json.JSONDecodeError as error:
        raise UsageError(f"not valid JSON: {error}") from error


def format_duration(seconds: float | None) -> str:
    """A duration as a terse `1h 2m` / `3m 4s` / `5s`, or `?` when unknown."""
    if seconds is None:
        return "?"
    total = int(seconds)
    hours, remainder = divmod(total, 3600)
    minutes, rest = divmod(remainder, 60)
    if hours:
        return f"{hours}h {minutes}m"
    if minutes:
        return f"{minutes}m {rest}s"
    return f"{rest}s"


def cache_bytecode() -> None:
    """Write the bytecode of nock's own modules this process loaded that has
    none current, when `PYTHONDONTWRITEBYTECODE` kept Python from it: nock runs
    on every hook, and compiling it afresh each time is much of a call's time.
    The project's own modules are left as the variable says."""
    if not sys.dont_write_bytecode:
        return
    for module in list(sys.modules.values()):
        source, cached = getattr(module, "__file__", None), getattr(module, "__cached__", None)
        if not source or not cached or not Path(source).is_relative_to(PACKAGE):
            continue
        try:
            status = os.stat(source)
        except OSError:
            continue
        try:
            with open(cached, "rb") as handle:
                header = handle.read(16)
        except OSError:
            header = b""
        if header == (
            importlib.util.MAGIC_NUMBER
            + bytes(4)
            + (int(status.st_mtime) & 0xFFFFFFFF).to_bytes(4, "little")
            + (status.st_size & 0xFFFFFFFF).to_bytes(4, "little")
        ):
            continue
        # Imported only when something is to be written: it loads traceback.
        import py_compile

        try:
            py_compile.compile(
                source,
                cfile=cached,
                doraise=True,
                invalidation_mode=py_compile.PycInvalidationMode.TIMESTAMP,
            )
        except (OSError, py_compile.PyCompileError):
            continue


def posix_shell() -> list[str]:
    """What runs a command line: `sh -c`, as the commands projects configure
    are written for it; on Windows, where it is seldom on PATH, Git for
    Windows' own beside `git`."""
    if sys.platform == "win32" and not shutil.which("sh") and (git := shutil.which("git")):
        bundled = Path(git).resolve().parent.parent / "bin" / "sh.exe"
        if bundled.is_file():
            return [str(bundled), "-c"]
    return ["sh", "-c"]


def terminal(stream: IO[str]) -> bool:
    """Whether `stream` is a terminal someone can answer on. Windows' `isatty`
    says so of NUL too (a character device, as services and test runners hand
    stdin over), so there the console must know the handle."""
    try:
        descriptor = stream.fileno()
    except (OSError, ValueError, AttributeError):
        return False
    if not os.isatty(descriptor):
        return False
    if sys.platform != "win32":
        return True
    import ctypes
    import msvcrt

    mode = ctypes.c_ulong()
    handle = msvcrt.get_osfhandle(descriptor)
    return bool(ctypes.windll.kernel32.GetConsoleMode(handle, ctypes.byref(mode)))


def matches(path: str, globs: list[str]) -> bool:
    """Whether the globs take in the path: the last that matches it decides,
    and one starting with `!` leaves it out."""
    taken = False
    for glob in globs:
        excluded = glob.startswith("!")
        if compiled(glob.removeprefix("!")).fullmatch(path):
            taken = not excluded
    return taken


@functools.cache
def compiled(glob: str) -> re.Pattern[str]:
    """`**` is any directories (`a/**/b` takes `a/b`), `*` and `?` stay
    within one, the rest is literal."""
    parts, index = [], 0
    while index < len(glob):
        if glob.startswith("**/", index):
            parts.append("(?:.*/)?")
            index += 3
        elif glob.startswith("**", index):
            parts.append(".*")
            index += 2
        elif glob[index] == "*":
            parts.append("[^/]*")
            index += 1
        elif glob[index] == "?":
            parts.append("[^/]")
            index += 1
        else:
            parts.append(re.escape(glob[index]))
            index += 1
    return re.compile("".join(parts))

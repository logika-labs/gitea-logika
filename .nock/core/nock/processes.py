"""Supervised processes: one command run to a bounded conclusion — recorded,
streamed to its log as it goes (so the log survives a SIGKILL), killed on
silence or deadline with every process it started, and handed back
condensed."""

from __future__ import annotations

import contextlib
import json
import os
import queue
import shutil
import signal
import subprocess
import sys
import threading
import time
from collections.abc import Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any

from nock.condense import clean, excerpt
from nock.errors import ExitCode
from nock.utils import now

if TYPE_CHECKING:
    from nock.project import Project

# Seconds a streamed child gets to stop on an interrupt before it is killed.
INTERRUPT_GRACE = 5
# A dot on stderr per this many seconds of silence, so a watcher knows the process is alive.
HEARTBEAT = 60
# Exit codes that say the command could not be run at all, not that it said no.
NOT_RUNNABLE = (126, 127)
# Windows' CREATE_NEW_PROCESS_GROUP, which subprocess defines only there.
NEW_PROCESS_GROUP = 0x00000200


@dataclass
class Output:
    """What a supervised process left: its exit code, its output condensed,
    and where the full log is."""

    code: int
    lines: list[str]
    log: Path
    note: str | None = None
    run: int | None = None
    streamed: bool = False
    """The caller has seen it already, as it was printed."""

    @property
    def ok(self) -> bool:
        return self.code == 0

    @property
    def text(self) -> str:
        """The condensed output, whole."""
        return "\n".join(self.lines)

    @property
    def raw(self) -> str:
        """The output exactly as the process wrote it."""
        return self.log.read_text(encoding="utf-8", errors="replace")

    def excerpt(self, characters: int) -> str:
        """The condensed output within `characters`, keeping the end, with the
        log's path when anything was left out."""
        text, cut = excerpt(self.lines, characters)
        if cut:
            text += f"\n(full log: {self.log})"
        if self.note:
            text += f"\nnock: {self.note}"
        return text


class Supervisor:
    """Runs one command to a bounded conclusion. Silence, not elapsed time, is
    the hang signal; a heartbeat dot on stdout tells a caller watching the
    output that the child is quiet but alive. A bound of 0 is no bound.

    Streamed, the output is also passed to stdout as it arrives and the child
    reads the caller's stdin: for servers, and for commands someone watches
    or answers (a deploy, a login). Its process group then gets the caller's
    terminal, as a shell's job does, so it can prompt on it (`ssh`, `sudo`) and
    Ctrl-C reaches it; an interrupt from elsewhere asks it to stop (SIGINT)
    before it is killed.

    On Windows a child that is not streamed gets a process group of its own,
    so the console's Ctrl-C passes it by, and is killed with its whole tree
    (`taskkill /T /F`); a streamed one shares the console, which hands it the
    Ctrl-C itself."""

    def __init__(
        self,
        project: Project,
        command: list[str],
        directory: Path | None = None,
        deadline: float | None = None,
        silence: float | None = None,
        environment: dict[str, str] | None = None,
        echo: bool = False,
        call: int | None = None,
        session: str | None = None,
        stdin: str | None = None,
        stream: bool = False,
    ) -> None:
        settings = project.configuration
        self.project = project
        self.command = command
        self.directory = directory or project.here
        deadline = deadline if deadline is not None else float(settings.get("run.deadline"))
        self.deadline = deadline if deadline > 0 else float("inf")
        silence = silence if silence is not None else float(settings.get("run.silence"))
        self.silence = silence if silence > 0 else float("inf")
        self.environment = environment
        self.echo = echo
        self.call = call
        self.session = session if session is not None else project.current_session()
        self.stdin = stdin
        self.streaming = stream
        self.received: queue.Queue[bytes] = queue.Queue()

    def run(self) -> Output:
        """Spawn, stream, bound and record."""
        store = self.project.store
        number = store.insert(
            "runs",
            {
                "call": self.call,
                "command": json.dumps(self.command),
                "directory": str(self.directory),
                "session": self.session,
                "started": now(),
                "supervisor": os.getpid(),
            },
        )
        log_path = self.project.logs / f"run-{number}.log"
        chunks: list[bytes] = []
        with log_path.open("wb", buffering=0) as log:
            try:
                terminal = self.terminal()
                process = subprocess.Popen(
                    self.program(),
                    stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT,
                    stdin=subprocess.PIPE
                    if self.stdin is not None
                    else (None if self.streaming else subprocess.DEVNULL),
                    cwd=self.directory,
                    env=self.environment,
                    # On Windows the session and the process group are ignored, and the child
                    # gets a process group of its own unless streamed.
                    start_new_session=not self.streaming,
                    process_group=0 if self.streaming and sys.platform != "win32" else None,
                    preexec_fn=(lambda: hand_terminal(terminal, 0))
                    if terminal is not None
                    else None,
                    creationflags=NEW_PROCESS_GROUP
                    if sys.platform == "win32" and not self.streaming
                    else 0,
                )
            except (FileNotFoundError, PermissionError) as error:
                note = f"cannot run {self.command[0]}: {error.strerror or error}"
                store.update(
                    "runs",
                    number,
                    {"finished": now(), "exit_code": ExitCode.PRECONDITIONS, "note": note},
                )
                return Output(ExitCode.PRECONDITIONS, [], log_path, note, number)
            store.update("runs", number, {"pid": process.pid})
            self.received = pump(process)
            if self.stdin is not None and process.stdin is not None:
                with contextlib.suppress(BrokenPipeError):
                    process.stdin.write(self.stdin.encode())
                process.stdin.close()
            try:
                with terminate_as_interrupt():
                    if terminal is not None:
                        hand_terminal(terminal, process.pid)
                    try:
                        code, note = self.stream(process, log, chunks)
                    finally:
                        if terminal is not None:
                            hand_terminal(terminal, 0)
            except KeyboardInterrupt:
                if self.streaming:
                    self.wind_down(process, log, chunks)
                kill_group(process)
                store.update(
                    "runs",
                    number,
                    {"finished": now(), "exit_code": ExitCode.KILLED, "note": "interrupted"},
                )
                raise
        store.update("runs", number, {"finished": now(), "exit_code": code, "note": note})
        text = b"".join(chunks).decode(errors="replace")
        return Output(code, clean(text, self.directory), log_path, note, number, self.streaming)

    def program(self) -> list[str]:
        """The command line to start: on Windows its program found as PATH and
        PATHEXT say, since Windows starts a `.cmd` or `.bat` (npm's, pnpm's)
        only by its full name."""
        if sys.platform != "win32":
            return self.command
        return [shutil.which(self.command[0]) or self.command[0], *self.command[1:]]

    def wind_down(self, process: subprocess.Popen[bytes], log: Any, chunks: list[bytes]) -> None:
        """Ask the child's group to stop, and keep its last words, for a grace
        period."""
        if sys.platform != "win32":
            with contextlib.suppress(ProcessLookupError, PermissionError):
                os.killpg(process.pid, signal.SIGINT)
        self.deadline = self.silence = INTERRUPT_GRACE
        with contextlib.suppress(KeyboardInterrupt):
            self.stream(process, log, chunks)

    def terminal(self) -> int | None:
        """The caller's terminal, when a streamed child should have it; Windows
        has no foreground process group to hand over."""
        if (
            sys.platform == "win32"
            or not self.streaming
            or self.stdin is not None
            or threading.current_thread() is not threading.main_thread()
        ):
            return None
        try:
            descriptor = sys.stdin.fileno()
            return (
                descriptor
                if os.isatty(descriptor) and os.tcgetpgrp(descriptor) == os.getpgrp()
                else None
            )
        except (OSError, ValueError):
            return None

    def stream(
        self, process: subprocess.Popen[bytes], log: Any, chunks: list[bytes]
    ) -> tuple[int, str | None]:
        started = last_output = last_dot = time.monotonic()
        open_stream = True
        while True:
            moment = time.monotonic()
            if moment - started > self.deadline:
                kill_group(process)
                return ExitCode.TIMED_OUT, f"still running after {self.deadline:g}s; killed"
            if moment - last_output > self.silence:
                kill_group(process)
                return ExitCode.HUNG, f"no output for {self.silence:g}s; killed as hung"
            if (
                self.echo
                and not self.streaming
                and moment - max(last_output, last_dot) >= HEARTBEAT
            ):
                last_dot = moment
                sys.stderr.write(f".[{int(moment - started)}s]")
                sys.stderr.flush()
            chunk = None
            if open_stream:
                with contextlib.suppress(queue.Empty):
                    chunk = self.received.get(timeout=0.5)
            if chunk is not None:
                if chunk:
                    log.write(chunk)
                    chunks.append(chunk)
                    if self.streaming:
                        sys.stdout.buffer.write(chunk)
                        sys.stdout.flush()
                    last_output = time.monotonic()
                else:
                    open_stream = False
                continue
            if process.poll() is not None:
                code = process.returncode
                if code < 0:
                    return 128 - code, f"killed by signal {-code}"
                if code in NOT_RUNNABLE:
                    return code, "the command could not be run (not found or not executable)"
                return code, None
            if not open_stream:
                time.sleep(0.05)


def pump(process: subprocess.Popen[bytes]) -> queue.Queue[bytes]:
    """The child's output as it arrives, from a thread reading its pipe (a
    pipe cannot be waited on with a timeout on Windows); an empty chunk is its
    end."""
    assert process.stdout is not None
    descriptor = process.stdout.fileno()
    received: queue.Queue[bytes] = queue.Queue()

    def read() -> None:
        while True:
            try:
                chunk = os.read(descriptor, 65536)
            except OSError:
                chunk = b""
            received.put(chunk)
            if not chunk:
                return

    threading.Thread(target=read, daemon=True).start()
    return received


@contextlib.contextmanager
def terminate_as_interrupt() -> Iterator[None]:
    """For the duration, SIGTERM stops a run the way Ctrl-C does."""
    try:
        previous = signal.signal(signal.SIGTERM, raise_interrupt)
    except ValueError:  # not the main thread
        yield
        return
    try:
        yield
    finally:
        signal.signal(signal.SIGTERM, previous)


def raise_interrupt(signal_number: int, frame: object) -> None:
    raise KeyboardInterrupt


def kill_group(process: subprocess.Popen[bytes]) -> None:
    """Kill the child's process group (on Windows its process tree); a group
    already gone, or one no longer ours to signal (macOS says EPERM once its
    leader exited and what is left moved on), leaves the child itself to kill."""
    if sys.platform == "win32":
        subprocess.run(
            ["taskkill", "/T", "/F", "/PID", str(process.pid)],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        with contextlib.suppress(OSError):
            process.kill()
        process.wait()
        return
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except (ProcessLookupError, PermissionError):
        with contextlib.suppress(ProcessLookupError, PermissionError):
            process.kill()
    process.wait()


def hand_terminal(descriptor: int, group: int) -> None:
    """Make `group` (0: the calling process's own) the terminal's foreground,
    as a shell does for a job; a process outside the foreground that does this
    is stopped by SIGTTOU unless it ignores it. Never on Windows, which has no
    terminal to hand over (`Supervisor.terminal`)."""
    assert sys.platform != "win32"
    previous = signal.signal(signal.SIGTTOU, signal.SIG_IGN)
    try:
        with contextlib.suppress(OSError):
            os.tcsetpgrp(descriptor, group or os.getpgrp())
    finally:
        signal.signal(signal.SIGTTOU, previous)

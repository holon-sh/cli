"""Run an application's MCP server and record what it answers to the list requests the CLI names.

The server's description and
capabilities, and its pages or error for each list METHOD, asked by a client that advertises the
EXTENSIONS JSON object, are printed on stdout; a failure is a diagnostic on stderr with status 2,
or status 3 with the uninstalled package's name as the last line. The runner re-runs itself without
user site packages or the caller's environment, serving the application's files, the standard
library and its environment's installed packages (mcp and pydantic among them). The server sees the
same world on every machine: an empty environment, a fixed clock and seeded randomness, so its
contract is the same everywhere. Reading files outside the application, its packages and the
standard library, writing files, sockets and child processes raise naming the capability. The
interpreter is the application's environment when that has mcp, else the tooling's; the CLI chooses.
"""

from __future__ import annotations

import asyncio
import datetime
import importlib.abc
import importlib.machinery
import importlib.util
import json
import os
import random
import sys
import sysconfig
import time
import traceback
from collections.abc import Sequence
from pathlib import Path
from types import ModuleType
from typing import TYPE_CHECKING, Any, Self, TextIO

if TYPE_CHECKING:
    from mcp.server import MCPServer, Server

EPOCH = 315532800  # 1980-01-01T00:00:00Z, the instant the frozen clock shows
MONOTONIC = time.monotonic
WRITES = os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_APPEND | os.O_TRUNC


class Unavailable(RuntimeError):
    """A capability that contract evaluation does not have."""


class Clients(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    """Serves generated client stubs when they have not been written yet."""

    def __init__(self, root: Path, clients: dict[str, str]) -> None:
        self.clients = {
            ".".join(Path(p).with_suffix("").parts).removesuffix(".__init__"): (
                str(root / p),
                src,
            )
            for p, src in clients.items()
        }

    def find_spec(
        self, name: str, path: Sequence[str] | None, target: ModuleType | None = None
    ) -> importlib.machinery.ModuleSpec | None:
        if name in self.clients:
            spec = importlib.machinery.PathFinder.find_spec(name, path, target)
            if spec is None or spec.origin is None:
                return importlib.machinery.ModuleSpec(name, self)
        return None

    def exec_module(self, module: ModuleType) -> None:
        filename, source = self.clients[module.__name__]
        exec(compile(source, filename, "exec"), module.__dict__)  # noqa: S102


class FrozenDatetime(datetime.datetime):
    @classmethod
    def now(cls, tz: datetime.tzinfo | None = None) -> Self:
        instant = cls.fromtimestamp(EPOCH, tz or datetime.UTC)
        return instant if tz else instant.replace(tzinfo=None)

    utcnow = today = now


class FrozenDate(datetime.date):
    @classmethod
    def today(cls) -> Self:
        return cls(1980, 1, 1)


def freeze(root: Path) -> None:
    """Give the server the same world on every machine, for every caller, libraries included."""
    os.environ.clear()
    random.seed(0)
    os.urandom = lambda size: bytes(size)
    time.time = time.monotonic = lambda: float(EPOCH)
    time.time_ns = lambda: EPOCH * 10**9
    FrozenDatetime.__name__ = FrozenDatetime.__qualname__ = "datetime"
    FrozenDate.__name__ = FrozenDate.__qualname__ = "date"
    datetime.datetime, datetime.date = FrozenDatetime, FrozenDate  # type: ignore[misc]
    readable = (
        root,
        Path(__file__).resolve(),
        Path(sysconfig.get_paths()["stdlib"]).resolve(),
        *(Path(p).resolve() for p in sys.path if p),
    )

    def audit(event: str, args: tuple[Any, ...]) -> None:
        if event == "open":
            file, mode, flags = args
            if isinstance(file, int):
                return
            path = Path(os.fsdecode(file)).resolve()
            if (mode and any(c in mode for c in "wax+")) or (
                flags and bool(flags & WRITES)
            ):
                raise Unavailable(
                    f"open {path} for writing is unavailable: contract evaluation has no file writes"
                )
            if not any(path.is_relative_to(directory) for directory in readable):
                raise Unavailable(
                    f"open {path} is unavailable: contract evaluation has no files outside the application, its packages and the standard library"
                )
        elif event.startswith("socket."):
            raise Unavailable(
                f"{event} is unavailable: contract evaluation has no network"
            )
        elif event in ("subprocess.Popen", "os.system", "os.posix_spawn", "os.exec"):
            raise Unavailable(
                f"{event} is unavailable: contract evaluation has no child processes"
            )

    sys.addaudithook(audit)


class Loop(asyncio.SelectorEventLoop):
    """The client's event loop keeps a running clock under the frozen one."""

    def time(self) -> float:
        return MONOTONIC()


def find_server(module: object) -> MCPServer | Server[Any]:
    from mcp.server import MCPServer, Server

    servers = {
        name: value
        for name, value in vars(module).items()
        if isinstance(value, (MCPServer, Server))
    }
    if "server" in servers:
        return servers["server"]
    if len(servers) == 1:
        return next(iter(servers.values()))
    found = ", ".join(sorted(servers)) or "none"
    raise LookupError(
        f"expose one MCPServer or Server as the module attribute server (found {found})"
    )


async def catalog(
    server: MCPServer | Server[Any], extensions: dict[str, Any], methods: list[str]
) -> dict[str, Any]:
    from mcp import types
    from mcp.client import Client
    from mcp.client.extension import advertise
    from mcp.server import MCPServer
    from mcp.server.lowlevel.server import lifespan
    from pydantic import BaseModel, ConfigDict

    # A lifespan is the server's startup, which an in-process Client enters before listing
    # (https://github.com/modelcontextprotocol/python-sdk/blob/v2.3.0/src/mcp/client/client.py#L118).
    # Listing the catalog does not start the server, so the SDK's no-op lifespan stands in
    # (https://github.com/modelcontextprotocol/python-sdk/blob/v2.3.0/src/mcp/server/lowlevel/server.py#L115-L117).
    lowlevel = server._lowlevel_server if isinstance(server, MCPServer) else server
    lowlevel.lifespan = lifespan

    class Page(BaseModel):
        model_config = ConfigDict(extra="allow")

    advertised = [advertise(name, settings) for name, settings in extensions.items()]
    lists: dict[str, Any] = {}
    async with Client(server, extensions=advertised) as client:
        for method in methods:
            pages: list[dict[str, Any]] = []
            try:
                while not pages or pages[-1].get("nextCursor"):
                    cursor = pages[-1]["nextCursor"] if pages else None
                    request = types.Request[types.PaginatedRequestParams, str](
                        method=method,
                        params=types.PaginatedRequestParams(cursor=cursor),
                    )
                    answered = await client.session.send_request(request, Page)
                    pages.append(answered.model_dump())
                lists[method] = {"pages": pages}
            except Exception as error:  # noqa: BLE001
                lists[method] = {"error": diagnostic(error)}
        info, capabilities = client.server_info, client.server_capabilities
    return {
        "serverInfo": info.model_dump(by_alias=True, exclude_none=True) if info else {},
        "capabilities": capabilities.model_dump(by_alias=True, exclude_none=True),
        "lists": lists,
    }


def diagnostic(error: BaseException) -> str:
    """A traceback of the application's frames, ending with error."""
    frames = [
        frame
        for frame in traceback.extract_tb(error.__traceback__)
        if frame.filename != __file__ and not frame.filename.startswith("<frozen")
    ]
    trace = traceback.format_list(frames) + traceback.format_exception_only(error)
    return f"Traceback (most recent call last):\n{''.join(trace)}"


def contract(
    root: Path,
    entry: str,
    extensions: dict[str, Any],
    clients: dict[str, str],
    methods: list[str],
    stdout: TextIO,
) -> int:
    """Run one entry, ask its server for each method's pages and print them; return the exit status."""
    os.chdir(root)  # relative paths name application files, wherever the runner started
    path = root / entry
    sys.path[:0] = list(dict.fromkeys([str(root), str(path.parent)]))
    if clients:
        sys.meta_path.insert(0, Clients(root, clients))
    loop = Loop()  # before freezing: its wakeup channel is a socket pair
    try:
        freeze(root)
        # Import the entry as a script beside its project would, without its __main__ block.
        spec = importlib.util.spec_from_file_location(path.stem, path)
        if spec is None or spec.loader is None:
            raise ImportError(f"cannot import {path}")
        module = sys.modules[path.stem] = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        result = loop.run_until_complete(
            catalog(find_server(module), extensions, methods)
        )
    except (Exception, SystemExit) as error:  # noqa: BLE001 - application code can raise anything
        sys.stderr.write(f"{entry}: {diagnostic(error)}")
        if isinstance(error, ModuleNotFoundError) and error.name:
            sys.stderr.write(error.name.partition(".")[0] + "\n")
            return 3
        return 2
    json.dump(result, stdout)
    stdout.flush()  # Python 3.11 loses it at exit once the server's world is frozen
    return 0


if __name__ == "__main__":
    if os.environ.get("HOLON_EXTRACT") != "1":
        # Without user site packages, the caller's environment or bytecode beside the sources,
        # and with the same string hashes, so set order does not vary between runs.
        argv = [sys.executable, "-s", "-P", "-B", *sys.argv]
        os.execve(sys.executable, argv, {"PYTHONHASHSEED": "0", "HOLON_EXTRACT": "1"})
    root, entry, extensions, clients, *methods = sys.argv[1:]
    # The contract is all that stdout carries; whatever the application prints goes to stderr.
    stdout = os.fdopen(os.dup(1), "w")
    os.dup2(2, 1)
    sys.exit(
        contract(
            Path(root).resolve(),
            entry,
            json.loads(extensions),
            json.loads(clients),
            methods,
            stdout,
        )
    )

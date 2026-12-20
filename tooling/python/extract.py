"""Run an application's MCP server and record what it answers to the list requests the CLI names.

The server's description and
capabilities, and its pages or error for each list METHOD, asked by a client that advertises the
EXTENSIONS JSON object, are printed on stdout; a failure is a diagnostic on stderr with status 2,
or status 3 with the uninstalled package's name as the last line. The runner re-runs itself without
site packages or the caller's environment, where an import finder serves the application's files, the
standard library and its environment's installed packages (mcp and pydantic among them), and names
any module it cannot serve. The server sees the same world on every machine: an empty
environment, a fixed clock and seeded randomness, so its contract is the same everywhere. Reading
files outside the application, its packages and the standard library, writing files, sockets and
child processes raise naming the capability. The interpreter is the application's environment when
that has mcp, else the tooling's; the CLI chooses.
"""

from __future__ import annotations

import asyncio
import builtins
import datetime
import importlib.abc
import importlib.machinery
import importlib.util
import io
import json
import os
import random
import socket
import subprocess
import sys
import sysconfig
import time
import traceback
from collections.abc import Sequence
from pathlib import Path
from types import ModuleType
from typing import TYPE_CHECKING, Any, NoReturn, Self, TextIO

if TYPE_CHECKING:
    from mcp.server import MCPServer, Server

STDLIB = Path(sysconfig.get_paths()["stdlib"]).resolve()
EPOCH = 315532800  # 1980-01-01T00:00:00Z, the instant the frozen clock shows
MONOTONIC = time.monotonic


class Unavailable(RuntimeError):
    """A capability that contract evaluation does not have."""


class MissingModule(ModuleNotFoundError):
    """A module that neither the application nor its installed packages provide."""


class Clients(importlib.abc.SourceLoader):
    def __init__(self, path: Path, source: str) -> None:
        self.path, self.source = path, source

    def get_filename(self, name: str) -> str:
        return str(self.path)

    def get_data(self, path: str) -> bytes:
        return self.source.encode()


class Finder(importlib.abc.MetaPathFinder):
    """Serves the application's files and installed packages."""

    def __init__(self, root: Path, entry: Path, clients: dict[str, str]) -> None:
        packages = installed()
        self.search = list(dict.fromkeys([str(root), str(entry.parent), *packages]))
        self.clients = {
            ".".join(Path(p).with_suffix("").parts).removesuffix(".__init__"): Clients(
                root / p, source
            )
            for p, source in clients.items()
        }
        # importlib.metadata finds distributions on sys.path; imports still go through find_spec.
        sys.path.extend(d for d in packages if d not in sys.path)

    def find_spec(
        self, name: str, path: Sequence[str] | None, target: ModuleType | None = None
    ) -> importlib.machinery.ModuleSpec | None:
        if path is None and name in sys.stdlib_module_names:
            return None
        spec = importlib.machinery.PathFinder.find_spec(
            name, self.search if path is None else path, target
        )
        if name in self.clients and (spec is None or spec.origin is None):
            return importlib.machinery.ModuleSpec(name, self.clients[name])
        if spec is None and path is None:
            raise MissingModule(
                f"No module named {name!r}; install the application's dependencies "
                "or commit holon-contract.json",
                name=name,
            )
        return spec


def installed() -> list[str]:
    """The environment's package directories, which -S leaves off sys.path."""
    # Without site, a virtual environment's prefix is not applied; it is the interpreter's parent.
    venv = str(Path(sys.executable).parent.parent)
    paths = (
        sysconfig.get_paths("venv", vars={"base": venv, "platbase": venv})
        if Path(venv, "pyvenv.cfg").is_file()
        else sysconfig.get_paths()
    )
    found = list(dict.fromkeys([paths["purelib"], paths["platlib"]]))
    for directory in list(found):
        for pth in sorted(Path(directory).glob("*.pth")):
            for line in pth.read_text().splitlines():
                stripped = line.strip()
                entry = Path(directory, stripped)
                if (
                    stripped
                    and not stripped.startswith(("#", "import"))
                    and entry.is_dir()
                ):
                    found.append(str(entry.resolve()))
    return found


class FrozenDatetime(datetime.datetime):
    @classmethod
    def now(cls, tz: datetime.tzinfo | None = None) -> Self:
        instant = cls.fromtimestamp(EPOCH, tz or datetime.UTC)
        return instant if tz else instant.replace(tzinfo=None)

    @classmethod
    def utcnow(cls) -> Self:
        return cls.now()

    @classmethod
    def today(cls) -> Self:
        return cls.now()


class FrozenDate(datetime.date):
    @classmethod
    def today(cls) -> Self:
        return cls(1980, 1, 1)


def freeze(finder: Finder) -> None:
    """Give the server the same world on every machine, for every caller, libraries included."""
    os.environ.clear()
    random.seed(0)
    for (owner, name), value in (
        ((os, "urandom"), lambda size: bytes(size)),
        ((time, "time"), lambda: float(EPOCH)),
        ((time, "time_ns"), lambda: EPOCH * 10**9),
        ((time, "monotonic"), lambda: float(EPOCH)),
        ((datetime, "datetime"), FrozenDatetime),
        ((datetime, "date"), FrozenDate),
    ):
        if isinstance(value, type):
            value.__name__ = value.__qualname__ = name
        setattr(owner, name, value)
    for owner, names, capability in (
        (socket, "socket socketpair create_connection getaddrinfo", "network"),
        (subprocess, "Popen run call check_call check_output", "child processes"),
        (
            os,
            "system popen execl execle execlp execlpe execv execve execvp execvpe",
            "child processes",
        ),
    ):
        for name in names.split():
            real = getattr(owner, name)

            def fail(
                *_: object,
                _msg: str = f"{owner.__name__}.{name} is unavailable: contract evaluation has no {capability}",
                **__: object,
            ) -> NoReturn:
                raise Unavailable(_msg)

            # A class stays a class, so annotations such as subprocess.Popen[bytes] still evaluate.
            replacement: object = (
                type(
                    real.__name__,
                    (real,),
                    {"__init__": fail, "__module__": real.__module__},
                )
                if isinstance(real, type)
                else fail
            )
            setattr(owner, name, replacement)
    readable = [STDLIB, *(Path(p).resolve() for p in finder.search)]
    real_open, real_os_open = builtins.open, os.open

    def check(name: str, file: Any, writing: bool) -> None:
        path = Path(os.fsdecode(file)).resolve()
        if writing:
            raise Unavailable(
                f"{name} {path} for writing is unavailable: contract evaluation has no file writes"
            )
        if not any(path.is_relative_to(directory) for directory in readable):
            raise Unavailable(
                f"{name} {path} is unavailable: contract evaluation has no "
                "files outside the application, its packages and the standard library"
            )

    def frozen_open(file: Any, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if not isinstance(file, int):
            check("open", file, any(flag in mode for flag in "wax+"))
        return real_open(file, mode, *args, **kwargs)

    def frozen_os_open(path: Any, flags: int, *args: Any, **kwargs: Any) -> int:
        writes = os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_APPEND | os.O_TRUNC
        check("os.open", path, bool(flags & writes))
        return real_os_open(path, flags, *args, **kwargs)

    builtins.open = io.open = frozen_open
    os.open = frozen_os_open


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
    (
        server._lowlevel_server if isinstance(server, MCPServer) else server
    ).lifespan = lifespan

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
                    pages.append(
                        (await client.session.send_request(request, Page)).model_dump()
                    )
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
        f
        for f in traceback.extract_tb(error.__traceback__)
        if f.filename != __file__ and not f.filename.startswith("<frozen")
    ]
    trace = traceback.format_list(frames)
    trace += (
        [f"{type(error).__name__}: {error}\n"]
        if isinstance(error, MissingModule)
        else traceback.format_exception_only(error)
    )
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
    finder = Finder(root, path, clients)
    sys.meta_path.insert(0, finder)
    loop = Loop()  # before freezing: its wakeup channel is a socket pair
    try:
        freeze(finder)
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
        if isinstance(error, MissingModule) and error.name:
            sys.stderr.write(error.name.partition(".")[0] + "\n")
            return 3
        return 2
    json.dump(result, stdout)
    stdout.flush()  # Python 3.11 loses it at exit once the server's world is frozen
    return 0


if __name__ == "__main__":
    root, entry, extensions, clients, *methods = sys.argv[1:]
    if not sys.flags.no_site:
        # Without site packages, the caller's environment or bytecode beside the sources, and with
        # the same string hashes, so set order does not vary between runs.
        os.execve(
            sys.executable,
            [sys.executable, "-s", "-S", "-P", "-B", *sys.argv],
            {"PYTHONHASHSEED": "0"},
        )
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

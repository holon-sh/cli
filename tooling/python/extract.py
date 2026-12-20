"""Run an application's MCP server in a sandbox and record its catalog responses."""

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
from typing import Any, NoReturn, Self

STDLIB = Path(sysconfig.get_paths()["stdlib"]).resolve()
EPOCH = 315532800
MONOTONIC = time.monotonic


class MissingModule(ModuleNotFoundError):
    pass


class Finder(importlib.abc.MetaPathFinder):
    def __init__(self, root: Path, entry: Path, clients: dict[str, str]) -> None:
        self.root, self.packages = root, installed()
        self.search = list(
            dict.fromkeys([str(root), str(entry.parent), *self.packages])
        )
        self.clients = {
            ".".join(Path(p).with_suffix("").parts).removesuffix(".__init__"): Clients(
                root / p, src
            )
            for p, src in clients.items()
        }
        sys.path.extend(d for d in self.packages if d not in sys.path)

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


class Clients(importlib.abc.SourceLoader):
    def __init__(self, path: Path, source: str) -> None:
        self.path, self.source = path, source

    def get_filename(self, name: str) -> str:
        return str(self.path)

    def get_data(self, path: str) -> bytes:
        return self.source.encode()


def installed() -> list[str]:
    venv = str(Path(sys.executable).parent.parent)
    paths = (
        sysconfig.get_paths("venv", vars={"base": venv, "platbase": venv})
        if Path(venv, "pyvenv.cfg").is_file()
        else sysconfig.get_paths()
    )
    found = list(dict.fromkeys([paths["purelib"], paths["platlib"]]))
    for directory in list(found):
        for pth in sorted(Path(directory).glob("*.pth")):
            for raw in pth.read_text().splitlines():
                if (
                    (line := raw.strip())
                    and not line.startswith(("#", "import"))
                    and (entry := Path(directory, line)).is_dir()
                ):
                    found.append(str(entry.resolve()))
    return found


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


def freeze(finder: Finder) -> None:
    os.environ.clear()
    random.seed(0)
    for (owner, name), value in {
        (os, "urandom"): lambda size: bytes(size),
        (time, "time"): lambda: float(EPOCH),
        (time, "time_ns"): lambda: EPOCH * 10**9,
        (time, "monotonic"): lambda: float(EPOCH),
        (datetime, "datetime"): FrozenDatetime,
        (datetime, "date"): FrozenDate,
    }.items():
        if isinstance(value, type):
            value.__name__ = value.__qualname__ = name
        setattr(owner, name, value)
    for owner, names, cap in (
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
                _message: str = f"{owner.__name__}.{name} is unavailable: contract evaluation has no {cap}",
                **__: object,
            ) -> NoReturn:
                raise RuntimeError(_message)

            val = (
                type(
                    real.__name__,
                    (real,),
                    {"__init__": fail, "__module__": real.__module__},
                )
                if isinstance(real, type)
                else fail
            )
            setattr(owner, name, val)
    readable = [finder.root, STDLIB, *(Path(p).resolve() for p in finder.packages)]
    real_open, real_os_open = builtins.open, os.open

    def check(name: str, file: Any, writing: bool) -> None:
        path = Path(os.fsdecode(file)).resolve()
        if writing:
            raise RuntimeError(
                f"{name} {path} for writing is unavailable: contract evaluation has no file writes"
            )
        if not any(path.is_relative_to(directory) for directory in readable):
            raise RuntimeError(
                f"{name} {path} is unavailable: contract evaluation has no files outside "
                "the application, its packages and the standard library"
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
    def time(self) -> float:
        return MONOTONIC()


async def catalog(
    module: ModuleType, extensions: dict[str, Any], methods: list[str]
) -> dict[str, Any]:
    from mcp import types
    from mcp.client import Client
    from mcp.client.extension import advertise
    from mcp.server import MCPServer, Server
    from mcp.server.lowlevel.server import lifespan
    from pydantic import BaseModel, ConfigDict

    servers = {
        name: value
        for name, value in vars(module).items()
        if isinstance(value, (MCPServer, Server))
    }
    if "server" in servers:
        server = servers["server"]
    elif len(servers) == 1:
        server = next(iter(servers.values()))
    else:
        found = ", ".join(sorted(servers)) or "none"
        raise LookupError(
            f"expose one MCPServer or Server as the module attribute server (found {found})"
        )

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


def main() -> int:
    root_arg, entry, extensions, clients, *methods = sys.argv[1:]
    if not sys.flags.no_site:
        os.execve(
            sys.executable,
            [sys.executable, "-s", "-S", "-P", "-B", *sys.argv],
            {"PYTHONHASHSEED": "0"},
        )
    stdout = os.fdopen(os.dup(1), "w")
    os.dup2(2, 1)
    root = Path(root_arg).resolve()
    os.chdir(root)
    path = root / entry
    finder = Finder(root, path, json.loads(clients))
    sys.meta_path.insert(0, finder)
    loop = Loop()
    try:
        freeze(finder)
        spec = importlib.util.spec_from_file_location(path.stem, path)
        if spec is None or spec.loader is None:
            raise ImportError(f"cannot import {path}")
        module = sys.modules[path.stem] = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        result = loop.run_until_complete(
            catalog(module, json.loads(extensions), methods)
        )
    except (Exception, SystemExit) as error:  # noqa: BLE001
        sys.stderr.write(f"{entry}: {diagnostic(error)}")
        if isinstance(error, MissingModule) and error.name:
            sys.stderr.write(error.name.partition(".")[0] + "\n")
            return 3
        return 2
    json.dump(result, stdout)
    stdout.flush()
    return 0


if __name__ == "__main__":
    sys.exit(main())

"""Run an application's MCP server in a frozen, PEP 578-audited interpreter and print its catalog lists."""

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
from typing import Any, NoReturn, Self

EPOCH = 315532800  # 1980-01-01T00:00:00Z
MONOTONIC = time.monotonic
WRITES = os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_APPEND | os.O_TRUNC


class Clients(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    def __init__(
        self, root: Path, clients: dict[str, str], *, fresh: bool = False
    ) -> None:
        self.fresh = fresh
        self.clients: dict[str, tuple[str, str, bool]] = {}
        self.parents: set[str] = set()
        for p, src in clients.items():
            parts = Path(p).with_suffix("").parts
            is_pkg = Path(p).name == "__init__.py"
            if is_pkg:
                parts = parts[:-1]
            mod = ".".join(parts)
            self.clients[mod] = (str(root / p), src, is_pkg)
            for i in range(1, len(parts)):
                self.parents.add(".".join(parts[:i]))

    def find_spec(
        self, name: str, path: Sequence[str] | None, target: ModuleType | None = None
    ) -> importlib.machinery.ModuleSpec | None:
        if name in self.clients:
            if not self.fresh:
                spec = importlib.machinery.PathFinder.find_spec(name, path, target)
                if spec is not None and spec.origin is not None:
                    return None
            filename, _, is_pkg = self.clients[name]
            is_package = is_pkg or name in self.parents
            found = importlib.machinery.ModuleSpec(
                name, self, origin=filename, is_package=is_package
            )
            if is_package:
                found.submodule_search_locations = (
                    [] if self.fresh else [str(Path(filename).parent)]
                )
            return found
        if name in self.parents:
            spec = importlib.machinery.PathFinder.find_spec(name, path, target)
            if spec is None:
                found = importlib.machinery.ModuleSpec(name, self, is_package=True)
                found.submodule_search_locations = []
                return found
        return None

    def exec_module(self, module: ModuleType) -> None:
        if entry := self.clients.get(module.__name__):
            filename, source, _ = entry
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
    os.environ.clear()
    random.seed(0)
    os.urandom = bytes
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

    def deny(what: str, cap: str) -> NoReturn:
        raise RuntimeError(f"{what} is unavailable: contract evaluation has no {cap}")

    def audit(event: str, args: tuple[Any, ...]) -> None:
        if event == "open":
            file, mode, flags = args
            if isinstance(file, int):
                return
            path = Path(os.fsdecode(file)).resolve()
            if (mode and any(c in mode for c in "wax+")) or (
                flags and bool(flags & WRITES)
            ):
                deny(f"open {path} for writing", "file writes")
            if not any(path.is_relative_to(directory) for directory in readable):
                deny(
                    f"open {path}",
                    "files outside the application, its packages and the standard library",
                )
        elif event.startswith("socket."):
            deny(event, "network")
        elif event in ("subprocess.Popen", "os.system", "os.posix_spawn", "os.exec"):
            deny(event, "child processes")

    sys.addaudithook(audit)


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
        k: v for k, v in vars(module).items() if isinstance(v, (MCPServer, Server))
    }
    if "server" in servers:
        server = servers["server"]
    elif getattr(servers.get("app"), "__holon_app__", False) is True:
        server = servers["app"]
    else:
        found = ", ".join(sorted(servers)) or "none"
        raise LookupError(
            f"expose an MCPServer or Server as the module attribute server (found {found})"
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
                    params = types.PaginatedRequestParams(
                        cursor=pages[-1]["nextCursor"] if pages else None
                    )
                    answered = await client.session.send_request(
                        types.Request[types.PaginatedRequestParams, str](
                            method=method, params=params
                        ),
                        Page,
                    )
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
    frames = [
        frame
        for frame in traceback.extract_tb(error.__traceback__)
        if frame.filename != __file__ and not frame.filename.startswith("<frozen")
    ]
    trace = traceback.format_list(frames) + traceback.format_exception_only(error)
    return f"Traceback (most recent call last):\n{''.join(trace)}"


def _alias_bare_entry(module_name: str, path: Path, module: ModuleType) -> None:
    bare = path.stem
    if (
        bare == module_name
        or bare in sys.modules
        or not bare.isidentifier()
        or bare in sys.stdlib_module_names
    ):
        return
    bare_spec = importlib.util.find_spec(bare)
    if (
        bare_spec is not None
        and bare_spec.origin
        and Path(bare_spec.origin).resolve() == path.resolve()
    ):
        sys.modules[bare] = module


def load_entry(root: Path, entry: str) -> ModuleType:
    path = root / entry
    resolved = path.resolve()
    rel_parts = Path(entry).with_suffix("").parts
    module_name = path.stem
    if len(rel_parts) > 1 and all(part.isidentifier() for part in rel_parts):
        for i in range(1, len(rel_parts)):
            pkg_parts = rel_parts[:i]
            pkg_name = ".".join(pkg_parts)
            if pkg_name in sys.modules:
                continue
            pkg_dir = root.joinpath(*pkg_parts)
            init_file = pkg_dir / "__init__.py"
            if init_file.is_file():
                pkg_spec = importlib.util.spec_from_file_location(
                    pkg_name, init_file, submodule_search_locations=[str(pkg_dir)]
                )
                if pkg_spec is None or pkg_spec.loader is None:
                    raise ImportError(f"cannot import {init_file}")
                pkg_mod = sys.modules[pkg_name] = importlib.util.module_from_spec(
                    pkg_spec
                )
                pkg_spec.loader.exec_module(pkg_mod)
            else:
                pkg_spec = importlib.machinery.ModuleSpec(
                    pkg_name, None, is_package=True
                )
                pkg_spec.submodule_search_locations = [str(pkg_dir)]
                sys.modules[pkg_name] = importlib.util.module_from_spec(pkg_spec)
        module_name = ".".join(rel_parts)
    candidates = (
        [sys.modules[module_name]] if module_name in sys.modules else []
    ) + list(sys.modules.values())
    for existing in candidates:
        existing_file = getattr(existing, "__file__", None)
        if isinstance(existing_file, str) and Path(existing_file).resolve() == resolved:
            sys.modules.setdefault(module_name, existing)
            _alias_bare_entry(module_name, path, existing)
            return existing
    spec = importlib.util.spec_from_file_location(module_name, path)
    if spec is None or spec.loader is None:
        raise ImportError(f"cannot import {path}")
    module = sys.modules[module_name] = importlib.util.module_from_spec(spec)
    _alias_bare_entry(module_name, path, module)
    spec.loader.exec_module(module)
    return module


if __name__ == "__main__":
    if os.environ.get("HOLON_EXTRACT") != "1":
        os.execve(
            sys.executable,
            [sys.executable, "-s", "-P", "-B", *sys.argv],
            {"PYTHONHASHSEED": "0", "HOLON_EXTRACT": "1"},
        )
    root_arg, entry, extensions_json, clients_json, *raw_methods = sys.argv[1:]
    fresh_clients = "--fresh-clients" in raw_methods
    methods = [m for m in raw_methods if m != "--fresh-clients"]
    stdout = os.fdopen(os.dup(1), "w")
    os.dup2(2, 1)
    root = Path(root_arg).resolve()
    os.chdir(root)
    path = root / entry
    sys.path[:0] = list(dict.fromkeys([str(root), str(path.parent)]))
    if clients := json.loads(clients_json):
        sys.meta_path.insert(0, Clients(root, clients, fresh=fresh_clients))
    loop = Loop()
    try:
        freeze(root)
        module = load_entry(root, entry)
        result = loop.run_until_complete(
            catalog(module, json.loads(extensions_json), methods)
        )
    except (Exception, SystemExit) as error:  # noqa: BLE001
        sys.stderr.write(f"{entry}: {diagnostic(error)}")
        if isinstance(error, ModuleNotFoundError) and error.name:
            sys.stderr.write(error.name.partition(".")[0] + "\n")
            sys.exit(3)
        sys.exit(2)
    json.dump(result, stdout)
    stdout.flush()  # Python 3.11 loses it at exit once the server's world is frozen

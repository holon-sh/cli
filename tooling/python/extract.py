"""Run an application's MCP server in a frozen, PEP 578-audited interpreter and print its catalog lists."""

from __future__ import annotations

import asyncio
import datetime
import importlib.abc
import importlib.machinery
import json
import os
import random
import sys
import sysconfig
import time
import traceback
from collections.abc import Iterator, Sequence
from pathlib import Path
from types import ModuleType
from typing import Any, NoReturn, Self

EPOCH = 315532800  # 1980-01-01T00:00:00Z
MONOTONIC = time.monotonic
WRITES = os.O_WRONLY | os.O_RDWR | os.O_CREAT | os.O_APPEND | os.O_TRUNC


class Clients(importlib.abc.MetaPathFinder, importlib.abc.Loader):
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
                return importlib.machinery.ModuleSpec(name, self, is_package=True)
        return None

    def exec_module(self, module: ModuleType) -> None:
        filename, source = self.clients[module.__name__]
        exec(compile(source, filename, "exec"), module.__dict__)  # noqa: S102


class Answering(type):
    def __getattr__(cls, name: str) -> Any:
        if name.startswith("__"):
            raise AttributeError(name)
        return cls

    def __getitem__(cls, key: object) -> Any:
        return cls

    def __iter__(cls) -> Iterator[Any]:
        return iter(())

    def __call__(cls, *arguments: object, **named: object) -> Any:
        return cls


class Anything(metaclass=Answering):
    """What an application gets of its clients while it only declares: a value and a type in one."""

    @classmethod
    def __get_pydantic_core_schema__(cls, source: object, handler: object) -> Any:
        from pydantic_core import core_schema

        # An object with an id is the one type that the SDK takes wherever a function can have one of its clients' types.
        member = core_schema.typed_dict_field(core_schema.str_schema())
        return core_schema.typed_dict_schema({"id": member})


class StandIns(importlib.abc.MetaPathFinder, importlib.abc.Loader):
    """Takes the place of the clients, also of written ones, which may lack what it now requires."""

    def __init__(self, clients: dict[str, str]) -> None:
        self.packages = {".".join(Path(p).parent.parts) + "." for p in clients}

    def find_spec(
        self, name: str, path: Sequence[str] | None, target: ModuleType | None = None
    ) -> importlib.machinery.ModuleSpec | None:
        if f"{name}.".startswith(tuple(self.packages)):
            return importlib.machinery.ModuleSpec(name, self, is_package=True)
        return None

    def exec_module(self, module: ModuleType) -> None:
        module.__dict__["__getattr__"] = lambda name: getattr(Anything, name)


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


class ServesNothing(Exception):
    """The entry starts, and defines no server under any name."""


async def catalog(
    module: ModuleType, extensions: dict[str, Any], methods: list[str]
) -> dict[str, Any]:
    from mcp import types
    from mcp.client import Client
    from mcp.client.extension import advertise
    from mcp.server import MCPServer, Server
    from mcp.server.lowlevel.server import lifespan
    from pydantic import BaseModel, ConfigDict

    held = getattr(getattr(module, "app", None), "server", None)
    server = {"server": held, **vars(module)}["server"]
    served = (MCPServer, Server)
    if not isinstance(server, served):
        app = getattr(sys.modules.get("holon.app"), "App", ())
        wanted = "define app, an App of holon, or server, an MCPServer or Server"
        named = [k for k, v in vars(module).items() if isinstance(v, (*served, app))]
        found = ", ".join(sorted(named))
        raise (
            LookupError(f"{wanted} (found {found})") if found else ServesNothing(wanted)
        )

    # A lifespan is the server's startup, which an in-process Client enters before listing
    # (https://github.com/modelcontextprotocol/python-sdk/blob/v2.3.0/src/mcp/client/client.py#L118).
    # Listing the catalog does not start the server, so the SDK's no-op lifespan stands in
    # (https://github.com/modelcontextprotocol/python-sdk/blob/v2.3.0/src/mcp/server/lowlevel/server.py#L115-L117).
    lowlevel = server._lowlevel_server if isinstance(server, MCPServer) else server
    lowlevel.lifespan = lifespan

    class Page(BaseModel):
        model_config = ConfigDict(extra="allow")

    async def answer(context: object, params: object) -> types.ElicitResult:
        return types.ElicitResult(action="cancel")

    advertised = [advertise(name, settings) for name, settings in extensions.items()]
    lists: dict[str, Any] = {}
    async with Client(
        server, extensions=advertised, elicitation_callback=answer
    ) as client:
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


if __name__ == "__main__":
    if os.environ.get("HOLON_EXTRACT") != "1":
        os.execve(
            sys.executable,
            [sys.executable, "-s", "-P", "-B", *sys.argv],
            {"PYTHONHASHSEED": "0", "HOLON_EXTRACT": "1"},
        )
    root_arg, entry, extensions_json, clients_json, *methods = sys.argv[1:]
    stdout = os.fdopen(os.dup(1), "w")
    os.dup2(2, 1)
    root = Path(root_arg).resolve()
    os.chdir(root)
    sys.path.insert(0, str(root))
    clients = json.loads(clients_json)
    sys.meta_path.insert(0, Clients(root, clients) if methods else StandIns(clients))
    loop = Loop()
    try:
        freeze(root)
        module = importlib.import_module(".".join(Path(entry).with_suffix("").parts))
        result = loop.run_until_complete(
            catalog(module, json.loads(extensions_json), methods)
        )
    except ServesNothing as error:
        sys.stderr.write(f"{entry}: {error}")
        sys.exit(4)
    except (Exception, SystemExit) as error:  # noqa: BLE001
        sys.stderr.write(f"{entry}: {diagnostic(error)}")
        if isinstance(error, ModuleNotFoundError) and error.name:
            sys.stderr.write(error.name.partition(".")[0] + "\n")
            sys.exit(3)
        sys.exit(2)
    json.dump(result, stdout)
    stdout.flush()  # Python 3.11 loses it at exit once the server's world is frozen

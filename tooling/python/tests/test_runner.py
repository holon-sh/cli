import json
import subprocess
import sys
from pathlib import Path
from textwrap import dedent

ROOT = Path(__file__).resolve().parents[1]
LIFESPAN = """
    from contextlib import asynccontextmanager
    @asynccontextmanager
    async def lifespan(server):
        raise RuntimeError("startup ran")
        yield
"""
SERVER = """
    from mcp.server import MCPServer
    from src.lifespan import lifespan
    server = MCPServer("orders", lifespan=lifespan)
    @server.tool(description=open("read.txt").read())
    def read(id: str) -> str:
        raise RuntimeError("must not be called")
    if __name__ == "__main__":
        raise RuntimeError("must not run as a script")
"""
LOW_LEVEL = """
    from mcp import types
    from mcp.server import Server
    from lifespan import lifespan
    async def tools(context, params):
        return types.ListToolsResult(tools=[types.Tool(name="lookup", input_schema={"type": "object"})])
    server = Server("low", on_list_tools=tools, lifespan=lifespan)
"""
FROZEN = """
    import os, random, time
    from datetime import datetime
    from mcp.server import MCPServer
    SEEN = f"{os.environ.get('API_KEY')} {time.time()} {datetime.now()} {random.random()}"
    server = MCPServer("frozen")
    @server.tool()
    def read(seen: str = SEEN) -> str:
        raise RuntimeError("must not be called")
"""


def write(directory: Path, files: dict[str, str]) -> Path:
    for name, source in files.items():
        (directory / name).parent.mkdir(parents=True, exist_ok=True)
        (directory / name).write_text(dedent(source))
    return directory


def extract(root: Path, entry: str = "server.py") -> dict:
    run = subprocess.run(
        [
            sys.executable,
            str(ROOT / "extract.py"),
            str(root),
            entry,
            "{}",
            "{}",
            "tools/list",
        ],
        capture_output=True,
        text=True,
        check=False,
    )
    assert run.returncode in (0, 2, 3), run.stderr
    if run.returncode == 0:
        pages = json.loads(run.stdout)["lists"]["tools/list"]["pages"]
        return {"tools": [tool for page in pages for tool in page["tools"]]}
    return {
        "diagnostic": run.stderr,
        "missing": run.stderr.splitlines()[-1] if run.returncode == 3 else None,
    }


def test_the_bundle_extracts_each_servers_catalog(tmp_path):
    orders = write(
        tmp_path / "orders",
        {
            "src/server.py": SERVER,
            "src/lifespan.py": LIFESPAN,
            "read.txt": "Read an order",
        },
    )
    low = write(tmp_path / "low", {"server.py": LOW_LEVEL, "lifespan.py": LIFESPAN})
    [read] = extract(orders, "src/server.py")["tools"]
    assert [read["name"], read["description"]] == ["read", "Read an order"]
    assert [tool["name"] for tool in extract(low)["tools"]] == ["lookup"]


def test_module_scope_environment_clock_and_randomness_give_one_contract(
    tmp_path, monkeypatch
):
    app = write(tmp_path / "frozen", {"server.py": FROZEN})
    contracts = []
    for key in ("first", "second"):
        monkeypatch.setenv("API_KEY", key)
        contracts.append(extract(app))
    assert [tool["name"] for tool in contracts[0]["tools"]] == ["read"]
    assert contracts[0] == contracts[1]


def test_effects_and_missing_packages_fail_naming_them(tmp_path):
    sources = {
        "socket": "import socket\n\nsocket.create_connection(('example.com', 443))\n",
        "write": "import json\n\njson.dump({}, open('cache.json', 'w'))\n",
        "missing": "import uninstalled\n",
        "typed": "import subprocess\nfrom mcp.server import MCPServer\nRunner = subprocess.Popen[bytes]\nserver = MCPServer('typed')\n",
    }
    result = {
        name: extract(write(tmp_path / name, {"server.py": source}))
        for name, source in sources.items()
    }
    for name, capability in (("socket", "network"), ("write", "file writes")):
        diagnostic = result[name]["diagnostic"]
        assert f'{name}/server.py", line 3' in diagnostic, diagnostic
        assert capability in diagnostic, diagnostic
    assert result["missing"]["missing"] == "uninstalled"
    assert result["typed"]["tools"] == []


def test_module_must_expose_server_attribute(tmp_path):
    sources = {
        "misnamed": "from mcp.server import MCPServer\napp = MCPServer('orders')\n",
        "wrong_type": "from mcp.server import MCPServer\nserver = 'not a server'\nother = MCPServer('orders')\n",
        "missing": "value = 1\n",
    }
    for name, expected in (
        ("misnamed", "(found app)"),
        ("wrong_type", "(found other)"),
        ("missing", "(found none)"),
    ):
        result = extract(write(tmp_path / name, {"server.py": sources[name]}))
        assert "LookupError" in result["diagnostic"], result
        assert "module attribute server" in result["diagnostic"], result
        assert expected in result["diagnostic"], result


def test_holon_app_attribute_extracts_without_weakening_raw_server_check(tmp_path):
    app_server = """
        from mcp.server import MCPServer

        class FakeApp(MCPServer):
            __holon_app__ = True

        app = FakeApp("orders")

        @app.tool()
        def greet(name: str) -> str:
            return name
    """
    extracted = extract(write(tmp_path / "holon_app", {"server.py": app_server}))
    assert [tool["name"] for tool in extracted["tools"]] == ["greet"]

    wrong_name = app_server.replace("app = FakeApp", "other = FakeApp").replace(
        "@app.tool()", "@other.tool()"
    )
    failed = extract(write(tmp_path / "wrong_holon_app", {"server.py": wrong_name}))
    assert "LookupError" in failed["diagnostic"], failed
    assert "(found other)" in failed["diagnostic"], failed

    both = """
        from mcp.server import MCPServer

        class FakeApp(MCPServer):
            __holon_app__ = True

        app = FakeApp("secondary")
        server = MCPServer("primary")

        @server.tool()
        def primary_tool() -> str:
            return "ok"
    """
    picked = extract(write(tmp_path / "both", {"server.py": both}))
    assert [tool["name"] for tool in picked["tools"]] == ["primary_tool"]


def test_nested_entry_supports_relative_reexports(tmp_path):
    app_module = """
        from mcp.server import MCPServer

        class FakeApp(MCPServer):
            __holon_app__ = True

        app = FakeApp("orders")

        @app.tool()
        def lookup(id: str) -> str:
            return id
    """
    namespace_pkg = write(
        tmp_path / "ns_pkg",
        {
            "src/server.py": "from .app import app\n",
            "src/app.py": app_module,
        },
    )
    assert [
        tool["name"] for tool in extract(namespace_pkg, "src/server.py")["tools"]
    ] == ["lookup"]

    regular_pkg = write(
        tmp_path / "reg_pkg",
        {
            "src/__init__.py": 'TAG = "ready"\n',
            "src/server.py": "from . import TAG\nfrom .app import app\nassert TAG == 'ready'\n",
            "src/app.py": app_module,
        },
    )
    assert [
        tool["name"] for tool in extract(regular_pkg, "src/server.py")["tools"]
    ] == ["lookup"]

    init_registered = write(
        tmp_path / "init_registered",
        {
            "src/__init__.py": """
                from .server import app

                @app.tool()
                def init_tool() -> str:
                    return "ok"
            """,
            "src/server.py": app_module,
        },
    )
    assert sorted(
        tool["name"] for tool in extract(init_registered, "src/server.py")["tools"]
    ) == ["init_tool", "lookup"]

    bare_sibling = write(
        tmp_path / "bare_sibling",
        {
            "src/server.py": """
                from mcp.server import MCPServer

                server = MCPServer("orders")
                import tools  # noqa: E402, F401
            """,
            "src/tools.py": """
                from server import server

                @server.tool()
                def sibling_tool() -> str:
                    return "ok"
            """,
        },
    )
    assert [
        tool["name"] for tool in extract(bare_sibling, "src/server.py")["tools"]
    ] == ["sibling_tool"]

    init_bare_import = write(
        tmp_path / "init_bare_import",
        {
            "src/__init__.py": """
                import server

                @server.app.tool()
                def bare_init_tool() -> str:
                    return "ok"
            """,
            "src/server.py": app_module,
        },
    )
    assert sorted(
        tool["name"] for tool in extract(init_bare_import, "src/server.py")["tools"]
    ) == ["bare_init_tool", "lookup"]

    missing_parent = write(
        tmp_path / "missing_parent",
        {
            "server.py": """
                from mcp.server import MCPServer
                from missing_pkg.apps import apps

                server = MCPServer("orders")

                @server.tool(description=apps.label)
                def ping() -> str:
                    return "ok"
            """,
        },
    )
    run = subprocess.run(
        [
            sys.executable,
            str(ROOT / "extract.py"),
            str(missing_parent),
            "server.py",
            "{}",
            json.dumps(
                {
                    "missing_pkg/apps/__init__.py": (
                        "class _Apps:\n    label = 'stubbed'\napps = _Apps()\n"
                    )
                }
            ),
            "tools/list",
        ],
        capture_output=True,
        text=True,
        check=True,
    )
    [ping] = [
        tool
        for page in json.loads(run.stdout)["lists"]["tools/list"]["pages"]
        for tool in page["tools"]
    ]
    assert [ping["name"], ping["description"]] == ["ping", "stubbed"]

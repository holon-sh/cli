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
APP = """
    from mcp.server import MCPServer
    class App:
        server = MCPServer("orders")
    app = App()
    @app.server.tool()
    def lookup(id: str) -> str:
        return id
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


def extract(
    root: Path, entry: str = "server.py", clients: dict[str, str] | None = None
) -> dict:
    run = subprocess.run(
        [
            sys.executable,
            str(ROOT / "extract.py"),
            str(root),
            entry,
            "{}",
            json.dumps(clients or {}),
            "tools/list",
        ],
        capture_output=True,
        text=True,
        check=False,
    )
    assert run.returncode in (0, 2, 3, 4), run.stderr
    if run.returncode == 0:
        pages = json.loads(run.stdout)["lists"]["tools/list"]["pages"]
        return {"tools": [tool for page in pages for tool in page["tools"]]}
    return {
        "diagnostic": run.stderr,
        "missing": run.stderr.splitlines()[-1] if run.returncode == 3 else None,
        "missing_client": run.stderr.splitlines()[-1] if run.returncode == 4 else None,
    }


def tools(root: Path, entry: str) -> list[str]:
    return sorted(tool["name"] for tool in extract(root, entry)["tools"])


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
        assert "define app" in result["diagnostic"], result
        assert expected in result["diagnostic"], result


def test_a_server_is_preferred_to_an_app(tmp_path):
    source = (
        APP
        + """
    server = MCPServer("primary")
    @server.tool()
    def primary() -> str:
        return "ok"
"""
    )
    assert tools(write(tmp_path, {"server.py": source}), "server.py") == ["primary"]


def test_a_nested_server_loads_as_a_module_of_its_package(tmp_path):
    files = {
        "src/__init__.py": """
            from .server import app
            @app.server.tool()
            def extra() -> str:
                return "ok"
        """,
        "src/server.py": "from .app import app",
        "src/app.py": APP,
    }
    assert tools(write(tmp_path, files), "src/server.py") == ["extra", "lookup"]


def test_staged_client_packages_load_submodules_and_missing_dep_is_not_missing_runtime(
    tmp_path,
):
    server = """
        from mcp.server import MCPServer
        from holon.apps.orders import Inputs, Outputs, Tools

        server = MCPServer("checkout")

        @server.tool()
        def inspect(item: Inputs.get) -> Outputs.get:
            _ = Tools
            return {"total": 1}
    """
    orders_pkg = """
        from typing_extensions import TypedDict

        class GetIn(TypedDict):
            id: str

        class GetOut(TypedDict):
            total: int

        class Inputs:
            get = GetIn

        class Outputs:
            get = GetOut

        class Tools:
            pass
    """
    app = write(tmp_path / "staged", {"server.py": server})
    staged = extract(
        app,
        clients={
            "holon/apps/__init__.py": "apps = object()\n",
            "holon/apps/orders/__init__.py": dedent(orders_pkg),
        },
    )
    assert "tools" in staged, staged
    assert [tool["name"] for tool in staged["tools"]] == ["inspect"]

    missing = extract(
        app,
        clients={"holon/apps/__init__.py": "apps = object()\n"},
    )
    assert missing["missing"] is None, missing
    assert missing["missing_client"] == "holon.apps.orders", missing
    assert "No module named 'holon.apps.orders'" in missing["diagnostic"]
    assert "is not a package" not in missing["diagnostic"]

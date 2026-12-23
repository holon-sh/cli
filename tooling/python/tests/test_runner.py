import json
import subprocess
import sys
from pathlib import Path
from textwrap import dedent

import pytest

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
    class App(MCPServer):
        __holon_app__ = True
    app = App("orders")
    @app.tool()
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
    root: Path,
    entry: str = "server.py",
    clients: dict[str, str] | None = None,
    *,
    fresh: bool = False,
) -> dict:
    cmd = [
        sys.executable,
        str(ROOT / "extract.py"),
        str(root),
        entry,
        "{}",
        json.dumps(clients or {}),
        "tools/list",
    ]
    if fresh:
        cmd.append("--fresh-clients")
    run = subprocess.run(
        cmd,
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


def tools(root: Path, entry: str, clients: dict[str, str] | None = None) -> list[str]:
    return sorted(tool["name"] for tool in extract(root, entry, clients)["tools"])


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


def test_virtual_dependency_client_packages_support_relative_imports(tmp_path):
    checkout = write(
        tmp_path / "checkout",
        {
            "server.py": """
                from mcp.server import MCPServer
                from holon.apps import apps

                server = MCPServer("checkout")

                @server.tool(description=apps.orders.label)
                def inspect(id: str) -> str:
                    return id
            """,
        },
    )
    clients = {
        "holon/apps/__init__.py": (
            "from . import orders\nclass _Apps:\n    orders = orders\napps = _Apps()\n"
        ),
        "holon/apps/orders/__init__.py": "from .client import label\n",
        "holon/apps/orders/client.py": 'label = "Inspect order via virtual client"\n',
    }
    [tool] = extract(checkout, clients=clients)["tools"]
    assert [tool["name"], tool["description"]] == [
        "inspect",
        "Inspect order via virtual client",
    ]

    # With stale on-disk holon/apps missing a newly added dependency, --fresh-clients overrides disk.
    stale_checkout = write(
        tmp_path / "stale_checkout",
        {
            "holon/apps/__init__.py": "class _Apps:\n    pass\napps = _Apps()\n",
            "server.py": """
                from mcp.server import MCPServer
                from holon.apps import apps

                server = MCPServer("checkout")

                @server.tool(description=apps.orders.label)
                def inspect(id: str) -> str:
                    return id
            """,
        },
    )
    stale_fail = extract(stale_checkout, clients=clients, fresh=False)
    assert "AttributeError" in stale_fail["diagnostic"], stale_fail
    [fresh_tool] = extract(stale_checkout, clients=clients, fresh=True)["tools"]
    assert [fresh_tool["name"], fresh_tool["description"]] == [
        "inspect",
        "Inspect order via virtual client",
    ]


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


@pytest.mark.parametrize(
    ("files", "expected"),
    [
        pytest.param(
            {
                "src/__init__.py": "TAG = 1",
                "src/server.py": "from . import TAG\nfrom .app import app",
                "src/app.py": APP,
            },
            ["lookup"],
            id="package",
        ),
        pytest.param(
            {
                "src/__init__.py": """
                    from .server import app
                    @app.tool()
                    def extra() -> str:
                        return "ok"
                """,
                "src/server.py": APP,
            },
            ["extra", "lookup"],
            id="package that imports its server",
        ),
        pytest.param(
            {
                "src/server.py": APP + "    import extra",
                "src/extra.py": """
                    from server import app
                    @app.tool()
                    def extra() -> str:
                        return "ok"
                """,
            },
            ["extra", "lookup"],
            id="module that imports its server by file name",
        ),
    ],
)
def test_a_nested_server_loads_once(tmp_path, files, expected):
    assert tools(write(tmp_path, files), "src/server.py") == expected


def test_a_client_loads_without_its_parent_package(tmp_path):
    source = """
        from generated.apps import label
        from mcp.server import MCPServer
        server = MCPServer("orders")
        @server.tool(name=label)
        def ping() -> str:
            return "ok"
    """
    clients = {"generated/apps/__init__.py": "label = 'stubbed'"}
    assert tools(write(tmp_path, {"server.py": source}), "server.py", clients) == [
        "stubbed"
    ]

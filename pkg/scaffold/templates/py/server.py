from pathlib import Path
from typing import Annotated

from mcp.server import MCPServer
from mcp.server.apps import APP_MIME_TYPE
from mcp.types import ToolAnnotations
from pydantic import Field

here = Path(__file__).parent
frontend = here / "dist/web"
view = "ui://{{.App}}/view.html"

server = MCPServer("{{.Name}}", version="0.1.0", description="The {{.App}} app")


@server.tool(annotations=ToolAnnotations(read_only_hint=True), meta={"ui": {"resourceUri": view}})
def greet(name: Annotated[str, Field(description="Who to greet.")]) -> str:
    """Greet someone by name."""
    return f"Hello, {name}!"


@server.resource(view, name="View", mime_type=APP_MIME_TYPE)
def read_view() -> str:
    return (here / "dist/mcp/index.html").read_text()

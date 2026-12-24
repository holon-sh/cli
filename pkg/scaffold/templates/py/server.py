from pathlib import Path
from typing import Annotated

from holon.app import App
from pydantic import Field

app = App(
    "{{.Name}}",
    version="0.1.0",
    description="The {{.App}} app",
    page=Path(__file__).parent / "dist",
)


@app.fn.read(page=True)
def greet(name: Annotated[str, Field(description="Who to greet.")]) -> str:
    """Greet someone by name."""
    return f"Hello, {name}!"

{{if .Page -}}
from pathlib import Path
{{end -}}
from typing import Annotated

from holon.app import App
from pydantic import Field

app = App(
    "{{.Name}}",
    version="0.1.0",
    description="The {{.App}} app",
{{- if .Page}}
    page=Path(__file__).parent / "dist",
{{- end}}
)


@app.fn.read{{if .Page}}(page=True){{end}}
def greet(name: Annotated[str, Field(description="Who to greet.")]) -> str:
    """Greet someone by name."""
    return f"Hello, {name}!"

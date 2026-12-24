from pathlib import Path
from typing import Annotated, TypedDict

from holon.app import App, fn
from pydantic import Field


class Greeting(TypedDict):
    result: str


@fn.read(page=True)
def greet(name: Annotated[str, Field(description="Who to greet.")]) -> Greeting:
    """Greet someone by name."""
    return {"result": f"Hello, {name}!"}


app = App(functions=[greet], page=Path(__file__).parent / "dist")

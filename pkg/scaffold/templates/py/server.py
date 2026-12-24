from pathlib import Path
from typing import Annotated

from holon.app import App, fn
from pydantic import Field
from typing_extensions import TypedDict


class Greeting(TypedDict):
    result: str


@fn.read(page=True)
def greet(name: Annotated[str, Field(description="Who to greet.")]) -> Greeting:
    """Greet someone by name."""
    return {"result": f"Hello, {name}!"}


app = App(functions=[greet], page=Path(__file__).parent / "dist")

"""Prints the functions of the application in the current directory, and what each of them uses.

mypy --export-ref-info says what the names of a module refer to, in a file for each module below the directory that this
program takes. holon check compares what the functions declare with what they can reach.
"""

import ast
import json
import os
import sys
from collections import defaultdict
from collections.abc import Iterator
from pathlib import Path
from typing import Any

READ = {"readOnlyHint": True}
functions: dict[str, dict[str, Any]] = {}
follows: list[tuple[dict[str, Any], str]] = []
bases: dict[str, list[str]] = {}


def last(target: str) -> str:
    return target.rpartition(".")[2]


def defined(id: str) -> str:
    """Returns the id of a method where its class has it from. mypy names it by the class it is called on."""
    owner, _, method = id.rpartition(".")
    if id not in functions:
        for base in bases.get(owner, []):
            if (found := defined(f"{base}.{method}")) in functions:
                return found
    return id


class Module:
    def __init__(self, path: Path, refs: Path) -> None:
        self.path = path
        source = path.read_bytes()
        self.tree, self.lines = ast.parse(source), source.splitlines()
        self.imported = defaultdict(set)
        for node in ast.walk(self.tree):
            if isinstance(node, ast.ImportFrom):
                for each in node.names:
                    self.imported[each.asname or each.name].add(each.name)
        self.refs = defaultdict(list)
        for ref in json.loads(refs.read_text()):
            target, line = ref["target"], ref["line"]
            self.refs[line, self.column(line, ref["column"]), last(target)].append(
                target
            )

    def column(self, line: int, column: int) -> int:
        """Returns 0 in a line that is not all ASCII, where mypy 2.5 is wrong about the column."""
        return column if self.lines[line - 1].isascii() else 0

    def targets(self, node: ast.AST) -> list[str]:
        """Returns what a name or an attribute is, by the full names that mypy has for it."""
        match node:
            case ast.Name(id=name):
                names = {name, *self.imported.get(name, ())}
            case ast.Attribute(attr=name):
                names = {name}
            case _:
                return []
        line, column = node.lineno, self.column(node.lineno, node.col_offset)
        return [id for each in names for id in self.refs.get((line, column, each), [])]

    def uses(self, *nodes: ast.AST) -> Iterator[dict[str, str]]:
        """Yields what the nodes name. In a.b that is b alone, unless b starts the task that the tool a makes."""
        skipped = set()
        for node in nodes:
            for each in ast.walk(node):
                if isinstance(each, ast.Attribute):
                    tool = any(
                        id.startswith("holon.apps.") for id in self.targets(each.value)
                    )
                    if not (each.attr == "start" and tool):
                        skipped.add(each.value)
                if each not in skipped:
                    yield from (
                        {"id": id, "at": self.at(each)} for id in self.targets(each)
                    )

    def at(self, node: Any) -> str:
        return f"{self.path}:{node.lineno}:{node.col_offset + 1}"

    def add(self, id: str, name: str, *nodes: ast.AST) -> dict[str, Any]:
        # The getter and the setter of a property have one id.
        function = functions.setdefault(id, {"id": id, "name": name, "uses": []})
        function["uses"] += self.uses(*nodes)
        return function

    def declare(self, function: dict[str, Any], by: ast.expr) -> bool:
        """Adds to a function what the decorator of the SDK declares of it."""
        given: dict[str | None, ast.expr] = {}
        if isinstance(by, ast.Call):
            given, by = {each.arg: each.value for each in by.keywords}, by.func
        match "".join(self.targets(by)[:1]).split("."):
            case ["holon", *_, "App", "fn"] | ["holon", *_, "_Fn", "write"]:
                adds = given.get("destructive")
                only = isinstance(adds, ast.Constant) and adds.value is False
                function["hints"] = {"destructiveHint": not only}
            case (
                ["holon", *_, "_Fn", "read"]
                | ["holon", *_, "App", "event"]
                | ["holon", *_, "TaskFn", "result"]
            ):
                function["hints"] = READ
            case ["holon", *_, "TaskFn", "update" | "cancel"]:
                assert isinstance(by, ast.Attribute)
                follows.append((function, "".join(self.targets(by.value)[:1])))
            case _:
                return False
        for hook in "confirm", "now":
            if hook in given:
                name = f"{function['name']}'s {hook}"
                self.add(self.at(given[hook]), name, given[hook])["hints"] = READ
        return True

    def read(self, node: ast.AST, scope: str) -> None:
        match node:
            case ast.FunctionDef(name=name) | ast.AsyncFunctionDef(name=name):
                scope = f"{scope}.{name}"
                function = self.add(scope, name, node.args, *node.body)
                for by in node.decorator_list:
                    if not self.declare(function, by):
                        function["uses"] += self.uses(by)
            case ast.ClassDef(name=name):
                # Python itself calls the methods with names such as __init__.
                scope = f"{scope}.{name}"
                own = [
                    each
                    for each in node.body
                    if not isinstance(each, ast.FunctionDef | ast.AsyncFunctionDef)
                    or each.name.startswith("__")
                ]
                self.add(scope, name, *node.bases, *node.decorator_list, *own)
                bases[scope] = [id for each in node.bases for id in self.targets(each)]
            case (
                ast.Assign(targets=[ast.Name(id=name)], value=value)
                | ast.AnnAssign(target=ast.Name(id=name), value=ast.expr() as value)
            ):
                function = self.add(f"{scope}.{name}", name, value)
                if isinstance(value, ast.Call) and value.args:
                    self.declare(function, value.func)
        for child in ast.iter_child_nodes(node):
            self.read(child, scope)


def modules(cache: Path) -> Iterator[tuple[str, Path, Path]]:
    """Yields the names of the application's modules, without the directories above their root, such as src."""
    paths = []
    for directory, inside, files in os.walk("."):
        skipped = {"venv", "node_modules", "site-packages"}
        inside[:] = [each for each in inside if each[0] != "." and each not in skipped]
        paths += [Path(directory, each) for each in files if each.endswith(".py")]
    found = set()
    for path in sorted(paths, key=lambda path: (len(path.parts), path)):
        for start in range(len(path.parts)):
            module = Path(*path.parts[start:]).with_suffix("")
            refs = cache / f"{module}.refs.json"
            if refs not in found and refs.exists():
                found.add(refs)
                parts = module.parts[:-1] if module.name == "__init__" else module.parts
                yield ".".join(parts), path, refs
                break


def tools(clients: dict[str, ast.Module]) -> None:
    """Adds the tools of the generated clients, by the names that mypy has for their methods."""
    methods = {}
    for name, client in clients.items():
        for node in client.body:
            match node:
                case ast.AnnAssign(
                    target=ast.Name(id="_METHODS"), value=ast.Dict() as value
                ):
                    methods[last(name)] = ast.literal_eval(value)
    if "holon.apps" not in clients:
        return
    for each in ast.walk(clients["holon.apps"]):
        match each:
            case ast.Call(
                func=ast.Attribute(value=ast.Name(id="Apps"), attr=app),
                args=[
                    _,
                    ast.Constant(value=str() as alias),
                    ast.Attribute(value=ast.Name(id=package)),
                    ast.Dict() as annotations,
                ],
            ):
                for tool, hints in ast.literal_eval(annotations).items():
                    if method := methods.get(package[1:], {}).get(tool):
                        id = f"holon.apps.Apps.{app}.{method}"
                        functions[id] = {
                            "id": id,
                            "name": f"{alias}.{tool}",
                            "uses": [],
                            "hints": hints,
                        }


def main(cache: Path) -> None:
    clients = {}
    for name, path, refs in modules(cache):
        if name.startswith("holon.apps"):
            clients[name] = ast.parse(path.read_bytes())
        elif not path.with_suffix(".pyi").exists():  # which mypy reads instead
            module = Module(path, refs)
            module.read(module.tree, name)
    tools(clients)
    for function, start in follows:
        function["hints"] = functions.get(start, {}).get("hints")
    for function in functions.values():
        for use in function["uses"]:
            use["id"] = defined(use["id"])
    json.dump([*functions.values()], sys.stdout)


main(*Path(sys.argv[1]).glob("[0-9]*"))

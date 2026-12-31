"""Prints the functions, variables and fields of the application in the current directory, and what each of them names.

mypy --export-ref-info says what the names of a module refer to, in a file for each module below the directory that this
program takes. holon check compares what the functions declare with what they can reach. An id is mypy's full name of what
it stands for.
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
Function = dict[str, Any]
FunctionDef = ast.FunctionDef | ast.AsyncFunctionDef

functions: dict[str, Function] = {}
members: defaultdict[str, dict[str, str]] = defaultdict(dict)
"""The ids of what a class, or a module, has itself, by their names."""
imported: defaultdict[str, set[str]] = defaultdict(set)
"""The names that an import, in any module, gives another."""


def last(target: str) -> str:
    return target.rpartition(".")[2]


def members_of(id: str) -> dict[str, str]:
    """Returns the ids of the members of a class by their names, each from the class that has it."""
    found: dict[str, str] = {}
    for base in reversed(functions.get(id, {}).get("bases", ())):
        found |= members_of(base)
    return found | members.get(id, {})


def settle(uses: list[Function]) -> None:
    """Names each member by the class that has it. mypy names it by the class it is called on."""
    for use in uses:
        owner, _, member = use["id"].rpartition(".")
        use["id"] = members_of(owner).get(member, use["id"])
        settle(use["of"])
    # A method that is not called on the way to a member, or to an assignment, is a property, which runs.
    ran = [
        each
        for use in uses
        for each in use["of"]
        if functions.get(each["id"], {}).get("method")
    ]
    uses[:] = [use for use in uses if use["id"]] + ran


def add(id: str, name: str, uses: list[Function]) -> Function:
    function = functions.setdefault(id, {"id": id, "name": name, "uses": []})
    function["uses"] += uses
    members[id.rpartition(".")[0]][last(id)] = id
    return function


class Module:
    def __init__(self, path: Path, refs: Path) -> None:
        self.path = path
        source = path.read_bytes()
        self.tree, self.lines = ast.parse(source), source.splitlines()
        for node in ast.walk(self.tree):
            if isinstance(node, ast.ImportFrom):
                for each in node.names:
                    imported[each.asname or each.name].add(each.name)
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
        if not isinstance(node, ast.Name | ast.Attribute):
            return []
        name = node.id if isinstance(node, ast.Name) else node.attr
        names = {name, *imported.get(name, ())}
        line, column = node.lineno, self.column(node.lineno, node.col_offset)
        return [id for each in names for id in self.refs.get((line, column, each), [])]

    def names(self, *nodes: ast.AST, as_value: bool = False) -> list[Function]:
        """Returns what the nodes name. As the value of a variable, that is not what an awaited call returns, which has run."""
        uses: list[Function] = []
        for node in nodes:
            match node:
                case ast.Await(value=ast.Call()) if as_value:
                    pass
                case ast.Name() | ast.Attribute() | ast.Subscript():
                    ran, named = self.place(node, as_value=as_value)
                    # An assignment does not use what the variable had before, but it goes through a property.
                    if isinstance(node.ctx, ast.Store):
                        named = [{"id": "", "at": "", "of": named}]
                    uses += ran + named
                case _:
                    later = isinstance(node, ast.Lambda | FunctionDef)
                    uses += self.names(
                        *ast.iter_child_nodes(node), as_value=as_value and not later
                    )
        return uses

    def place(
        self, node: ast.AST, *, as_value: bool
    ) -> tuple[list[Function], list[Function]]:
        """Returns what runs to get to a variable, an attribute or an element of one, and what a node that is one names."""
        match node:
            case ast.Subscript():
                ran, named = self.place(node.value, as_value=as_value)
                return ran + self.names(node.slice, as_value=as_value), named
            case ast.Name() | ast.Attribute():
                ran, named = [], []
                if isinstance(node, ast.Attribute):
                    ran, named = self.place(node.value, as_value=as_value)
                ids, at = self.targets(node), self.at(node)
                # Of the SDK's own methods, only start runs what it is called on.
                if last(ast.unparse(node)) != "start" and any(
                    id.startswith("holon.") for id in ids
                ):
                    named = []
                return ran, [{"id": id, "at": at, "of": named} for id in ids] or named
            case _:
                return self.names(node, as_value=as_value), []

    def at(self, node: Any) -> str:
        return f"{self.path}:{node.lineno}:{node.col_offset + 1}"

    def declare(self, function: Function, by: ast.expr) -> bool:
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
                function["follows"] = "".join(self.targets(by.value)[:1])
            case _:
                return False
        for hook in "confirm", "now":
            if hook in given:
                name = f"{function['name']}'s {hook}"
                add(self.at(given[hook]), name, self.names(given[hook])).update(
                    hints=READ
                )
        return True

    def read(self, node: ast.AST, scope: str, within: ast.AST) -> None:
        """Adds what the node defines. What is defined in a function belongs to that, unless it is declared itself."""
        nested = isinstance(within, FunctionDef)
        match node:
            case ast.FunctionDef(name=name) | ast.AsyncFunctionDef(name=name):
                scope = f"{scope}.{name}"
                declared: Function = {
                    "name": name,
                    "method": isinstance(within, ast.ClassDef),
                }
                others = [
                    by for by in node.decorator_list if not self.declare(declared, by)
                ]
                if not nested or len(others) < len(node.decorator_list):
                    uses = self.names(node.args, *node.body, *others)
                    add(scope, name, uses).update(declared)
                within = node
            case ast.ClassDef(name=name) if not nested:
                scope, within = f"{scope}.{name}", node
                # To make one runs its fields, and Python calls the methods with names such as __init__.
                own: list[ast.AST] = []
                for each in node.body:
                    if isinstance(each, FunctionDef) and each.name.startswith("__"):
                        own.append(each)
                    elif isinstance(each, ast.Assign | ast.AnnAssign) and each.value:
                        own.append(each.value)
                    if isinstance(each, ast.AnnAssign):
                        field = ast.unparse(each.target)
                        members[scope][field] = f"{scope}.{field}"
                bases = [
                    each.value if isinstance(each, ast.Subscript) else each
                    for each in node.bases
                ]
                add(scope, name, self.names(*bases, *node.decorator_list, *own)).update(
                    bases=[
                        id
                        for each in bases
                        for id in self.targets(each) or [ast.unparse(each)]
                    ]
                )
            case (
                ast.Assign(targets=targets, value=value)
                | ast.AugAssign(target=targets, value=value)
                | ast.AnnAssign(target=targets, value=ast.expr() as value)
                | ast.NamedExpr(target=targets, value=value)
                | ast.For(target=targets, iter=value)
                | ast.AsyncFor(target=targets, iter=value)
                | ast.withitem(optional_vars=ast.expr() as targets, context_expr=value)
            ):
                every = targets if isinstance(targets, list) else [targets]
                for target in (each for one in every for each in ast.walk(one)):
                    if isinstance(getattr(target, "ctx", None), ast.Store):
                        while isinstance(target, ast.Subscript):
                            target = target.value
                        for id in self.targets(target):
                            uses = self.names(value, as_value=True)
                            variable = add(id, last(id), uses)
                            if isinstance(value, ast.Call) and value.args:
                                self.declare(variable, value.func)
        for child in ast.iter_child_nodes(node):
            self.read(child, scope, within)


def modules(cache: Path) -> Iterator[tuple[str, Path, Path]]:
    """Yields the names of the application's modules, without the directories above their root, such as src."""
    paths = []
    for directory, inside, files in os.walk("."):
        skipped = {"venv", "node_modules", "site-packages"}
        inside[:] = [each for each in inside if each[0] != "." and each not in skipped]
        paths += [Path(directory, each) for each in files if each.endswith(".py")]
    found = set()
    for path in sorted(paths, key=lambda path: (-len(bytes(path)), path)):
        for start in range(len(path.parts)):
            module = Path(*path.parts[start:]).with_suffix("")
            refs = cache / f"{module}.refs.json"
            # What mypy writes of a module names its file, as it is or in JSON. That can be another one of the same name.
            written = bytes(path), json.dumps(str(path))[1:-1].encode()
            if refs not in found and any(
                name in each.read_bytes()
                for each in cache.glob(f"{module}.meta.*")
                for name in written
            ):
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
    for each in ast.walk(clients.get("holon.apps", ast.Module([], []))):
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
                        add(id, f"{alias}.{tool}", []).update(hints=hints)
                        add(id.rpartition(".")[0], alias, []).update(bases=[])


def main(cache: Path) -> None:
    clients, sources = {}, {}
    for name, path, refs in modules(cache):
        if name.startswith("holon.apps"):
            clients[name] = ast.parse(path.read_bytes())
        elif not path.with_suffix(".pyi").exists():  # which mypy reads instead
            sources[name] = Module(path, refs)
    for name, module in sources.items():
        module.read(module.tree, name, module.tree)
    tools(clients)
    described: set[str] = set()
    for function in functions.values():
        if start := function.pop("follows", ""):
            function["hints"] = functions.get(start, {}).get("hints")
        settle(function["uses"])
        if "bases" in function:
            function["members"] = members_of(function["id"])
        if any(last(base) == "Protocol" for base in function.get("bases", ())):
            function["requires"] = [*function["members"]]
            own = [
                functions[id]
                for id in members[function["id"]].values()
                if id in functions
            ]
            described |= {each["id"] for each in own if not each["uses"]}
    json.dump([f for id, f in functions.items() if id not in described], sys.stdout)


main(*Path(sys.argv[1]).glob("[0-9]*"))

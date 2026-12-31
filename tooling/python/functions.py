"""Prints the functions of the application in the current directory, what each of them uses, and where it keeps that.

mypy --export-ref-info says what the names of a module refer to, in a file for each module below the directory that this
program takes. holon check compares what the functions declare with what they can reach.

An id is mypy's full name of what it stands for, or one of these, where mypy has none:

    held F.x     a variable of the function F
    given F 0    the first argument of a call of F, or with a name in place of 0, the one with that name
    result F     what F returns
    get P        what reading P runs, if it is a property
"""

import ast
import json
import os
import sys
from collections import defaultdict
from collections.abc import Iterable, Iterator
from pathlib import Path
from typing import Any

READ = {"readOnlyHint": True}
CLIENTS = "holon.apps.Apps."
Use = dict[str, str]
FunctionDef = ast.FunctionDef | ast.AsyncFunctionDef

functions: dict[str, dict[str, Any]] = {}
passed: list[Use] = []
properties: set[str] = set()
imported: defaultdict[str, set[str]] = defaultdict(set)
"""The names that an import, in any module, gives another."""


def last(target: str) -> str:
    return target.rpartition(".")[2]


def written(node: ast.AST) -> str:
    """Returns the last name of a decorator or a base. mypy has none for those that it handles itself."""
    return last(ast.unparse(node).partition("[")[0])


def defined(id: str) -> str:
    """Returns the id of a member where its class has it from. mypy names it by the class it is called on."""
    owner, _, member = id.rpartition(".")
    of = functions.get(owner, {})
    if id not in functions and member not in of.get("members", ()):
        for base in of.get("bases", ()):
            found = defined(f"{base}.{member}")
            if found in functions or member in functions.get(
                found.rpartition(".")[0], {}
            ).get("members", ()):
                return found
    return id


def fields_of(id: str) -> list[str]:
    """Returns the fields of a class in the order that a dataclass takes them, with those of its bases first."""
    of = functions.get(id, {})
    inherited = [each for base in of.get("bases", ()) for each in fields_of(base)]
    return [*dict.fromkeys([*inherited, *of.get("fields", ())])]


def resolved(id: str) -> str:
    """Returns an id as the others have it, or nothing if it leads nowhere."""
    match id.split(" "):
        case ["get", read, by]:
            # What a library's method is called on, it may run or give back.
            by_library = by and not by.startswith("holon.") and not is_place(by)
            return defined(read) if by_library or defined(read) in properties else ""
        case ["result", called]:
            called = defined(called)
            if "members" in functions.get(called, {}):
                return called
            return "" if functions.get(called, {}).get("hints") else f"result {called}"
        case ["given", called, key] if "members" in functions.get(called, {}):
            # A class hands an argument to its __init__, or keeps it in a field.
            if (init := defined(f"{called}.__init__")) in functions:
                return f"given {init} {key}"
            fields = fields_of(called)
            if key.isdigit():
                key = fields[int(key)] if int(key) < len(fields) else ""
            return defined(f"{called}.{key}")
        case [_, *others] if others:
            return id
    return defined(id)


def is_kept(use: dict[str, Any]) -> bool:
    return not any(
        of == "await" or defined(of) in functions for of in use.pop("of", ())
    )


def is_place(id: str) -> bool:
    """Whether the app keeps things there. What one part of it gives a library, another does not get from there."""
    return " " in id or id in functions or id.rpartition(".")[0] in functions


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

    def named(self, *nodes: ast.AST) -> Iterator[tuple[ast.AST, list[str]]]:
        """Yields the names in the nodes, with their ids. In a.b that is b alone, unless b is the SDK's and runs a."""
        skipped: set[ast.AST] = set()
        for node in nodes:
            for each in ast.walk(node):
                match each:
                    case ast.Call(
                        func=ast.Attribute(
                            attr="call" | "start",
                            value=ast.Attribute(attr="tools" | "tasks") as client,
                        ),
                        args=[ast.Constant(value=str() as tool), *_],
                    ):
                        # A tool by its name in a string.
                        skipped.add(client)
                        yield (
                            each,
                            [
                                f"{id.rpartition('.')[0]}:{tool}"
                                for id in self.targets(client)
                            ],
                        )
                    case ast.Call(func=ast.Name(id="getattr"), args=[client, *_]):
                        yield (
                            each,
                            [
                                f"{CLIENTS}{last(id)}.tools"
                                for id in self.targets(client)
                                if id.startswith("holon.apps._")
                            ],
                        )
                    case ast.Attribute(
                        attr="cancel",
                        value=ast.Call(func=ast.Attribute(attr="task", value=tool)),
                    ):
                        yield tool, self.targets(tool)
                    case ast.Attribute(attr=attr, value=value) if value not in skipped:
                        skipped.add(value)
                        runs = attr in ("start", "call", "cancel", "update")
                        if runs and any(
                            id.startswith("holon.") for id in self.targets(each)
                        ):
                            yield value, self.targets(value)
                        else:
                            of = "".join(self.targets(each)[:1])
                            yield (
                                value,
                                [f"get {id} {of}" for id in self.targets(value)],
                            )
                if isinstance(each, ast.Name | ast.Attribute) and each not in skipped:
                    yield each, self.targets(each) or [""]

    def uses(self, *nodes: ast.AST) -> Iterator[Use]:
        """Yields what the nodes name, to call it or to hand it on."""
        for node, ids in self.named(*nodes):
            yield from ({"id": id, "at": self.at(node)} for id in ids if id)

    def places(self, scope: str, target: ast.AST) -> list[str]:
        if isinstance(target, ast.Tuple | ast.List):
            return [id for each in target.elts for id in self.places(scope, each)]
        while isinstance(target, ast.Subscript | ast.Starred):
            target = target.value
        local = [f"held {scope}.{target.id}"] if isinstance(target, ast.Name) else []
        return self.targets(target) or local

    def kept(self, scope: str, *values: ast.AST) -> Iterator[dict[str, Any]]:
        """Yields what the values may be or hold. That is not what they call, which has run, but what that returns.

        What a call takes, in "of", only a library's function may give back unseen, and not after an await.
        """
        called: set[ast.AST] = set()
        taken: dict[ast.AST, list[str]] = {}
        inside: list[tuple[ast.AST, list[str], bool]] = [
            (value, [], False) for value in values
        ]
        while inside:
            node, of, later = inside.pop()
            taken[node] = of
            later = later or isinstance(node, ast.Lambda | FunctionDef)
            match node:
                case ast.Call(func=func) if not later:
                    called.add(func)
                    of = [*of, *self.targets(func)]
                case ast.Await(value=ast.Call()) if not later:
                    of = [*of, "await"]
            inside += [(child, of, later) for child in ast.iter_child_nodes(node)]
        for name, ids in self.named(*values):
            of = [] if name in called else taken.get(name, [])
            for id in self.places(scope, name) if ids == [""] else ids:
                yield {
                    "id": f"result {id}" if name in called else id,
                    "at": self.at(name),
                    "of": of,
                }

    def holds(self, scope: str, *nodes: ast.AST) -> Iterator[Use]:
        """Yields what the nodes keep in variables, parameters and fields, and what they return."""

        def keep(places: Iterable[str], *values: ast.AST) -> Iterator[Use]:
            for use in self.kept(scope, *values):
                yield from ({"in": place, **use} for place in places)

        inner: set[ast.AST] = set()
        for node in nodes:
            for each in ast.walk(node):
                match each:
                    case ast.Assign(
                        targets=[ast.Tuple(elts=targets)], value=ast.Tuple(elts=values)
                    ) if len(targets) == len(values):
                        for target, value in zip(targets, values, strict=True):
                            yield from keep(self.places(scope, target), value)
                    case ast.Assign(targets=targets, value=value):
                        for target in targets:
                            yield from keep(self.places(scope, target), value)
                    case (
                        ast.AnnAssign(target=target, value=ast.expr() as value)
                        | ast.NamedExpr(target=target, value=value)
                        | ast.For(target=target, iter=value)
                        | ast.AsyncFor(target=target, iter=value)
                        | ast.withitem(
                            optional_vars=ast.expr() as target, context_expr=value
                        )
                    ):
                        yield from keep(self.places(scope, target), value)
                    case (
                        ast.Return(value=ast.expr() as value)
                        | ast.Yield(value=ast.expr() as value)
                        | ast.YieldFrom(value=value)
                    ) if each not in inner:
                        yield from keep([f"result {scope}"], value)
                    case ast.FunctionDef(name=name) | ast.AsyncFunctionDef(name=name):
                        # What it returns is not what the function around it does.
                        inner.update(ast.walk(each))
                        yield from keep([f"held {scope}.{name}"], each)
                    case ast.Call(func=func):
                        # What a library's method takes, what it is called on may keep.
                        on = (
                            self.places(scope, func.value)
                            if isinstance(func, ast.Attribute)
                            else []
                        )
                        for key, value in [
                            *enumerate(each.args),
                            *((of.arg, of.value) for of in each.keywords),
                        ]:
                            yield from keep(
                                [
                                    *(f"given {id} {key}" for id in self.targets(func)),
                                    *on,
                                ],
                                value,
                            )

    def at(self, node: Any) -> str:
        return f"{self.path}:{node.lineno}:{node.col_offset + 1}"

    def add(self, id: str, name: str, *nodes: ast.AST) -> dict[str, Any]:
        # The getter and the setter of a property have one id.
        function = functions.setdefault(
            id, {"id": id, "name": name, "uses": [], "holds": []}
        )
        function["uses"] += self.uses(*nodes)
        function["holds"] += self.holds(id, *nodes)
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
                function["follows"] = "".join(self.targets(by.value)[:1])
            case _:
                return False
        for hook in "confirm", "now":
            if hook in given:
                name = f"{function['name']}'s {hook}"
                self.add(self.at(given[hook]), name, given[hook])["hints"] = READ
        return True

    def read(self, node: ast.AST, scope: str, within: ast.AST) -> None:
        """Adds what the node defines. What is defined in a function belongs to that, unless it is declared itself."""
        nested = isinstance(within, FunctionDef)
        match node:
            case ast.FunctionDef(name=name) | ast.AsyncFunctionDef(name=name):
                scope, within = f"{scope}.{name}", node
                declared: dict[str, Any] = {"name": name}
                others = [
                    by for by in node.decorator_list if not self.declare(declared, by)
                ]
                if not nested or len(others) < len(node.decorator_list):
                    self.add(scope, name, node.args, *node.body, *others).update(
                        declared
                    )
                if any(written(by) in ("property", "cached_property") for by in others):
                    properties.add(scope)
                self.parameters(node, scope)
            case ast.ClassDef(name=name) if not nested:
                scope, within = f"{scope}.{name}", node
                methods = [each for each in node.body if isinstance(each, FunctionDef)]
                # Python itself calls the methods with names such as __init__.
                own = [
                    each
                    for each in node.body
                    if not isinstance(each, FunctionDef) or each.name.startswith("__")
                ]
                fields = [
                    each.target.id
                    for each in own
                    if isinstance(each, ast.AnnAssign)
                    and isinstance(each.target, ast.Name)
                ]
                self.add(scope, name, *node.bases, *node.decorator_list, *own).update(
                    fields=fields,
                    optional=fields,
                    members={
                        each: f"{scope}.{each}"
                        for each in [*fields, *(method.name for method in methods)]
                    },
                    bases=[
                        id
                        for each in node.bases
                        for id in self.targets(
                            each.value if isinstance(each, ast.Subscript) else each
                        )
                    ],
                    abstract="Protocol" in map(written, node.bases),
                )
            case (
                ast.Assign(targets=[ast.Name(id=name)], value=value)
                | ast.AnnAssign(target=ast.Name(id=name), value=ast.expr() as value)
            ) if not nested:
                variable = functions.setdefault(
                    f"{scope}.{name}",
                    {"id": f"{scope}.{name}", "name": name, "uses": []},
                )
                variable["uses"] += self.kept(scope, value)
                if isinstance(value, ast.Call) and value.args:
                    self.declare(variable, value.func)
        for child in ast.iter_child_nodes(node):
            self.read(child, scope, within)

    def parameters(self, node: ast.FunctionDef | ast.AsyncFunctionDef, id: str) -> None:
        """Says where the arguments of a call go."""
        taken = [each.arg for each in [*node.args.posonlyargs, *node.args.args]]
        bound = "members" in functions.get(
            id.rpartition(".")[0], {}
        ) and "staticmethod" not in map(written, node.decorator_list)
        named = taken + [each.arg for each in node.args.kwonlyargs]
        for key, name in [
            *enumerate(taken[1:] if bound else taken),
            *zip(named, named, strict=True),
        ]:
            passed.append(
                {"in": f"held {id}.{name}", "id": f"given {id} {key}", "at": ""}
            )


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
                of = f"{CLIENTS}{app}"
                uses = []
                for tool, hints in ast.literal_eval(annotations).items():
                    if method := methods.get(package[1:], {}).get(tool):
                        named = {"name": f"{alias}.{tool}", "hints": hints}
                        # By its method, and by its name in a string.
                        for id in f"{of}.{method}", f"{of}:{tool}":
                            functions[id] = {"id": id, **named}
                        uses.append({"id": f"{of}.{method}", "at": ""})
                # A name that only the running app knows may be that of any.
                for any_of in "tools", "tasks":
                    id = f"{of}.{any_of}"
                    functions[id] = {"id": id, "name": any_of, "uses": uses}


def main(cache: Path) -> None:
    clients, own = {}, {}
    for name, path, refs in modules(cache):
        if name.startswith("holon.apps"):
            clients[name] = ast.parse(path.read_bytes())
        elif not path.with_suffix(".pyi").exists():  # which mypy reads instead
            own[name] = Module(path, refs)
    for name, module in own.items():
        module.read(module.tree, name, module.tree)
        run = [
            each
            for each in module.tree.body
            if not isinstance(each, FunctionDef | ast.ClassDef)
        ]
        module.add(f"{name} as the app starts", "", *run)
    tools(clients)
    functions["parameters"] = {"id": "parameters", "name": "", "holds": passed}
    for function in functions.values():
        if start := function.pop("follows", ""):
            function["hints"] = functions.get(start, {}).get("hints")
    for function in functions.values():
        for kind in "uses", "holds":
            ends = [
                {**each, "id": resolved(each["id"]), "in": resolved(each.get("in", ""))}
                for each in function.get(kind, [])
                if is_kept(each)
            ]
            function[kind] = [
                each
                for each in ends
                if each["id"] and (kind == "uses" or is_place(each["in"]))
            ]
    json.dump([*functions.values()], sys.stdout)


main(*Path(sys.argv[1]).glob("[0-9]*"))

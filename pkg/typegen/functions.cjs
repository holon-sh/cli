// Prints the functions of the application in the current directory, and what each of them uses. holon check compares what
// they declare with what they can reach.
const fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const EFFECTS = { read: { readOnlyHint: true }, write: { destructiveHint: false }, destructive: { destructiveHint: true } };
const HOOKS = ["confirm", "content"], GENERATED = /^(.*\/generated\/holon-sh)\/tools\/([^/]+)\/index\.d\.mts$/;

async function functions(config) {
  const [{ API, SymbolFlags }, ast] = await Promise.all(["sync", "ast"].map(name => import(pathToFileURL(resolve(`typescript/${name}`)))));
  const api = new API({ cwd: process.cwd() }), found = new Map(), configs = new Set([config]);
  const isDeclared = node => node.name && [ast.isFunctionDeclaration, ast.isVariableDeclaration, ast.isBindingElement, ast.isClassDeclaration, ast.isMethodDeclaration, ast.isPropertyDeclaration, ast.isPropertyAssignment, ast.isShorthandPropertyAssignment, ast.isGetAccessorDeclaration].some(is => is(node));
  // Such a name is also that of a property: the one it is taken from, or the one it is given to.
  const isShorthand = node => ast.isBindingElement(node) || ast.isShorthandPropertyAssignment(node);
  const isName = node => ast.isIdentifier(node) || (ast.isStringLiteral(node) && (ast.isElementAccessExpression(node.parent) || [node.parent.name, node.parent.propertyName].includes(node)));

  function readProject({ program, checker }) {
    const idOf = symbol => {
      const [declared] = (symbol && symbol.flags & SymbolFlags.Alias ? checker.getAliasedSymbol(symbol) : symbol)?.declarations ?? [];
      return declared && `${declared.path}#${declared.index}`;
    };
    const symbolOf = (name, symbol) => {
      const { parent } = name;
      if (ast.isBindingElement(parent) && ast.isObjectBindingPattern(parent.parent) && name === (parent.propertyName ?? parent.name)) return checker.getPropertyOfType(checker.getTypeAtLocation(parent.parent), name.text);
      return ast.isShorthandPropertyAssignment(parent) ? checker.getShorthandAssignmentValueSymbol(parent) : symbol;
    };

    function readClient(file, [, slot, alias]) {
      const tools = file.statements.find(each => ast.isInterfaceDeclaration(each) && each.name.text === "Inputs").members.map(({ name }) => name);
      const index = p.join(slot, "index.mjs"), annotations = {};
      (function visit(node) {
        if (ast.isPropertyAssignment(node) && node.name.text === "annotations" && node.parent.parent.name?.text === alias) Object.assign(annotations, JSON.parse(node.initializer.getText()));
        node.forEachChild(visit);
      })(api.createSourceFile(index, fs.readFileSync(index, "utf8")).sourceFile);
      checker.getSymbolAtLocation(tools).forEach((symbol, i) => {
        const id = idOf(symbol);
        found.set(id, { id, name: `${alias}.${tools[i].text}`, hints: annotations[tools[i].text], uses: [] });
      });
    }

    function readSource(file) {
      const names = [], declared = [];
      (function visit(node, inside) {
        if (isName(node)) names.push(node);
        if (!inside && isDeclared(node)) declared.push(node);
        node.forEachChild(child => visit(child, inside || ast.isFunctionLike(node)));
      })(file, false);
      const symbols = new Map(checker.getSymbolAtLocation(names).map((symbol, i) => [names[i], symbol]));
      const at = node => {
        const { line, character } = file.getLineAndCharacterOfPosition(node.getStart());
        return `${p.relative(process.cwd(), file.fileName)}:${line + 1}:${character + 1}`;
      };
      const add = (id, name, hints, root, left = []) => {
        const uses = [], skipped = new Set(left);
        const use = name => symbols.has(name) && uses.push({ id: idOf(symbolOf(name, symbols.get(name))), at: at(name) });
        (function visit(node) {
          if (skipped.has(node) || (ast.isTypeNode(node) && !ast.isExpressionWithTypeArguments(node))) return;
          if (isDeclared(node) && !isShorthand(node) && isName(node.name)) skipped.add(node.name);
          // In a.b that is b alone, unless b starts the task that the tool a makes.
          if (ast.isPropertyAccessExpression(node) || ast.isElementAccessExpression(node)) {
            const { expression } = node, last = expression.name ?? expression.argumentExpression ?? expression;
            const starts = (node.name ?? node.argumentExpression).text === "start" && found.get(idOf(symbols.get(last)))?.hints;
            if (isName(last) && !starts) skipped.add(last);
          }
          use(node);
          node.forEachChild(visit);
        })(root);
        found.set(id, { id, name, hints, uses });
      };
      for (const node of declared) {
        const id = idOf(symbols.get(node.name)), name = node.name.text, hooks = [];
        if (!id) continue;
        // Naming a class makes one of it, and its other methods are named by themselves.
        const left = node.members?.filter(each => (ast.isFunctionLike(each) && !ast.isConstructorDeclaration(each)) || (each.initializer && ast.isFunctionLike(each.initializer))) ?? [];
        const made = ast.isVariableDeclaration(node) && node.initializer && ast.isCallExpression(node.initializer) && checker.getTypeAtLocation(node.name);
        const brand = made && checker.getTypeOfPropertyOfType(made, "~holon.fn");
        const hints = brand ? EFFECTS[checker.getTypeOfPropertyOfType(brand, "effect").value] : made && checker.getPropertyOfType(made, "~holon.event") ? EFFECTS.read : undefined;
        if (hints) (function visit(given) {
          if (ast.isCallExpression(given)) given.arguments.forEach(visit);
          else if (ast.isObjectLiteralExpression(given)) hooks.push(...given.properties.filter(each => HOOKS.includes(each.name?.text)));
        })(node.initializer);
        add(id, name, hints, node, [...left, ...hooks]);
        for (const hook of hooks) add(at(hook), `${name}'s ${hook.name.text}`, EFFECTS.read, hook);
      }
    }

    const files = program.getSourceFileNames().filter(name => !name.includes("/node_modules/"));
    for (const name of files) if (GENERATED.test(name)) readClient(program.getSourceFile(name), GENERATED.exec(name));
    for (const name of files) if (!/\.d\.[cm]?ts$/.test(name)) readSource(program.getSourceFile(name));
  }

  try {
    for (const each of configs) {
      const project = api.createSnapshot({ openProjects: [each] }).getConfiguredProject(each);
      if (!project) continue;
      for (const { path } of project.program.getProjectReferences() ?? []) configs.add(path.endsWith(".json") ? path : p.join(path, "tsconfig.json"));
      readProject(project);
    }
  } finally {
    api.close();
  }
  return [...found.values()];
}

function findConfig(directory) {
  const config = p.join(directory, "tsconfig.json"), parent = p.dirname(directory);
  return fs.existsSync(config) ? config : parent === directory ? undefined : findConfig(parent);
}

// App.fn needs TypeScript 7.1.
const config = findConfig(process.cwd()), reads = config && parseFloat(require(resolve("typescript/package.json")).version) >= 7.1;
(reads ? functions(config) : Promise.resolve([])).then(found => process.stdout.write(JSON.stringify(found)), error => {
  console.error(error);
  process.exitCode = 1;
});

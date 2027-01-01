// Checks the types of the application in the current directory with its own TypeScript, or prints its functions:
//   tsc FLAG...    runs tsc
//   hooks FILE...  checks the project and the deploy hooks that its tsconfig.json leaves out
//   functions      prints the functions, variables and fields, and what each of them names. holon check compares what the
//                  functions declare with what they can reach.
const cp = require("node:child_process"), fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const [mode, ...args] = process.argv.slice(1);
const outsideRootDir = 6059;
const EFFECTS = { read: { readOnlyHint: true }, write: { destructiveHint: false }, destructive: { destructiveHint: true } };
const STORES = ["EqualsToken", "BarBarEqualsToken", "QuestionQuestionEqualsToken", "AmpersandAmpersandEqualsToken"];
const HOOKS = ["confirm", "content"], GENERATED = /^(.*\/generated\/holon-sh)\/tools\/([^/]+)\/index\.d\.mts$/;

function compile(flags) {
  const manifest = resolve("typescript/package.json"), { bin } = require(manifest);
  const { error, status, signal } = cp.spawnSync(process.execPath, [p.join(p.dirname(manifest), typeof bin === "string" ? bin : bin.tsc), ...flags], { stdio: "inherit" });
  if (error) throw error;
  if (signal) process.kill(process.pid, signal);
  process.exitCode = status;
}

async function checkHooks(config) {
  const { version } = require(resolve("typescript/package.json"));
  if (parseFloat(version) < 7.1) throw `checking deploy hooks needs TypeScript 7.1 or later; this project has ${version}`;
  const { API, formatDiagnostics } = await import(pathToFileURL(resolve("typescript/sync")));
  const api = new API({ cwd: process.cwd() }), seen = new Set(), found = new Set();
  const report = diagnostics => diagnostics.forEach(diagnostic => found.add(formatDiagnostics([diagnostic], api)));
  const check = (file, hooks) => {
    if (seen.has(file) || !fs.existsSync(file)) return;
    seen.add(file);
    const { error } = api.readConfigFile(file), { fileNames, options, projectReferences = [], errors = [] } = api.parseConfigFile(file);
    const added = hooks.filter(hook => !fileNames.includes(hook) && (options.allowJs || !/\.[cm]?js$/i.test(hook)));
    const create = files => api.createProgram(files, { ...options, noEmit: true }, { projectReferences });
    const project = create(fileNames), program = added.length ? create([...fileNames, ...added]) : project;
    const own = new Set(project.getSourceFileNames()), raised = new Set(program.getProgramDiagnostics().map(({ text }) => text));
    report([...(error ? [error] : []), ...errors, ...project.getProgramDiagnostics(), ...program.getSyntacticDiagnostics()]);
    report(program.getGlobalDiagnostics().filter(({ text }) => !raised.has(text)));
    report(program.getSemanticDiagnostics().filter(({ code, fileName }) => code !== outsideRootDir || own.has(fileName)));
    for (const { path } of projectReferences) check(p.extname(path) === ".json" ? path : p.join(path, "tsconfig.json"), []);
  };
  try {
    check(config, args.map(file => p.resolve(file)));
  } finally {
    api.close();
  }
  process.stdout.write([...found].join(""));
  process.exitCode = found.size ? 2 : 0;
}

async function functions(config) {
  const [{ API, SymbolFlags, TypeFlags }, ast] = await Promise.all(["sync", "ast"].map(name => import(pathToFileURL(resolve(`typescript/${name}`)))));
  const api = new API({ cwd: process.cwd() }), found = new Map(), configs = new Set([config]);
  const isDescribed = node => ast.isPropertySignatureDeclaration(node) || ast.isMethodSignatureDeclaration(node) || ([ast.isMethodDeclaration, ast.isGetAccessorDeclaration, ast.isSetAccessorDeclaration].some(is => is(node)) && !node.body);
  const isOfType = node => [ast.isMethodDeclaration, ast.isPropertyDeclaration, ast.isPropertyAssignment, ast.isShorthandPropertyAssignment, ast.isGetAccessorDeclaration, ast.isSetAccessorDeclaration, isDescribed].some(is => is(node));
  const isDeclared = node => node.name && (isOfType(node) || [ast.isFunctionDeclaration, ast.isVariableDeclaration, ast.isBindingElement, ast.isClassDeclaration].some(is => is(node)));
  // Such a name is also that of a property: the one it is taken from, or the one it is given to.
  const isShorthand = node => ast.isBindingElement(node) || ast.isShorthandPropertyAssignment(node);
  const isName = node => ast.isIdentifier(node) || ast.isPrivateIdentifier(node) || (ast.isStringLiteral(node) && (ast.isElementAccessExpression(node.parent) || [node.parent.name, node.parent.propertyName].includes(node)));
  const isMember = node => ast.isPropertyAccessExpression(node) || (ast.isElementAccessExpression(node) && ast.isStringLiteral(node.argumentExpression));
  const isStore = node => ast.isBinaryExpression(node) && STORES.some(kind => node.operatorToken.kind === ast.SyntaxKind[kind]);
  const isInterface = node => ast.isInterfaceDeclaration(node) || ast.isTypeLiteralNode(node);
  const isType = node => ast.isTypeNode(node) && !ast.isExpressionWithTypeArguments(node);
  const isWrapped = node => [ast.isParenthesizedExpression, ast.isNonNullExpression, ast.isAsExpression, ast.isSatisfiesExpression].some(is => is(node));
  // Text or a number can't stand for a function that has its name.
  const isPlain = type => Boolean(type.flags & TypeFlags.Primitive) || (Boolean(type.flags & TypeFlags.Union) && type.getTypes().every(isPlain));
  const last = node => (isMember(node) ? (node.name ?? node.argumentExpression) : ast.isElementAccessExpression(node) ? last(node.expression) : node);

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
      const index = p.join(slot, "index.mjs"), annotations = {}, members = {};
      (function visit(node) {
        if (ast.isPropertyAssignment(node) && node.name.text === "annotations" && node.parent.parent.name?.text === alias) Object.assign(annotations, JSON.parse(node.initializer.getText()));
        node.forEachChild(visit);
      })(api.createSourceFile(index, fs.readFileSync(index, "utf8")).sourceFile);
      checker.getSymbolAtLocation(tools).forEach((symbol, i) => {
        const id = idOf(symbol);
        found.set(id, { id, name: `${alias}.${tools[i].text}`, hints: annotations[tools[i].text], uses: [] });
        members[tools[i].text] = id;
      });
      found.set(slot, { id: slot, name: alias, uses: [], members });
    }

    function readSource(file) {
      const names = [], declared = [], assigned = [], types = [];
      (function visit(node) {
        if (isName(node)) names.push(node);
        if (isDeclared(node)) declared.push(node);
        if (isStore(node)) assigned.push(node);
        if ([isInterface, ast.isClassDeclaration, ast.isClassExpression, ast.isObjectLiteralExpression].some(is => is(node))) types.push(node);
        node.forEachChild(visit);
      })(file);
      const symbols = new Map(checker.getSymbolAtLocation(names).map((symbol, i) => [names[i], symbol]));
      const at = node => {
        const { line, character } = file.getLineAndCharacterOfPosition(node.getStart());
        return `${p.relative(process.cwd(), file.fileName)}:${line + 1}:${character + 1}`;
      };

      // What a node names. As the value of a variable, it leaves out what an awaited call returns: that has run.
      const namesIn = (node, asValue, left = () => false) => {
        if (left(node) || isType(node) || (asValue && ast.isAwaitExpression(node) && ast.isCallExpression(node.expression))) return [];
        if (symbols.has(node) || ast.isPropertyAccessExpression(node) || ast.isElementAccessExpression(node)) return placeOf(node, asValue, left).flat();
        // This does not use what the variable had before.
        if (isStore(node)) return [...placeOf(node.left, asValue, left)[0], ...namesIn(node.right, asValue, left)];
        const uses = [];
        node.forEachChild(child => {
          if (child !== node.name || !isDeclared(node) || isShorthand(node)) uses.push(...namesIn(child, asValue && !ast.isFunctionLike(child), left));
        });
        return uses;
      };
      // What runs to get to a variable, a field or an element of one, and what a node that is one names.
      const placeOf = (node, asValue, left) => {
        if (isWrapped(node)) return placeOf(node.expression, asValue, left);
        const isElement = ast.isElementAccessExpression(node) && !isMember(node);
        if (!isElement && !isMember(node) && !symbols.has(node)) return [namesIn(node, asValue, left), []];
        const [ran, of] = isElement || isMember(node) ? placeOf(node.expression, asValue, left) : [[], []];
        if (isElement) return [[...ran, ...namesIn(node.argumentExpression, asValue, left)], of];
        const name = last(node), id = idOf(symbolOf(name, symbols.get(name)));
        // Of the SDK's own methods, only start runs what it is called on.
        const isIdle = /\/holon-sh\//.test(id?.replace(/\/generated\/holon-sh\//, "/")) && name.text !== "start";
        const use = { id, at: at(name), of: isIdle ? [] : of };
        return symbols.get(name)?.flags & SymbolFlags.Accessor ? [[...ran, use], []] : [ran, [use]];
      };
      const add = (id, name, uses, rest) => {
        const each = found.get(id) ?? { id, name, uses: [] };
        each.uses.push(...uses);
        found.set(id, Object.assign(each, rest));
      };

      for (const node of declared) {
        const own = idOf(symbols.get(node.name)), name = node.name.text;
        // A name in a pattern is assigned a part of what the pattern is, and one of a loop an element of what that goes through.
        const isPart = ast.isBindingElement(node) && ast.isArrayBindingPattern(node.parent), whole = isPart ? node.parent.parent : node, loop = whole.parent?.parent;
        const initializer = whole.initializer ?? (loop && ast.isForOfStatement(loop) && loop.initializer === whole.parent ? loop.expression : undefined);
        if (!own || isDescribed(node)) continue;
        const made = ast.isVariableDeclaration(node) && initializer && ast.isCallExpression(initializer) && checker.getTypeAtLocation(node.name);
        const brand = made && checker.getTypeOfPropertyOfType(made, "~holon.fn");
        const hints = brand ? EFFECTS[checker.getTypeOfPropertyOfType(brand, "effect").value] : made && checker.getPropertyOfType(made, "~holon.event") ? EFFECTS.read : undefined;
        const hooks = [];
        if (hints) (function visit(given) {
          if (ast.isCallExpression(given)) given.arguments.forEach(visit);
          else if (ast.isObjectLiteralExpression(given)) hooks.push(...given.properties.filter(each => HOOKS.includes(each.name?.text)));
        })(initializer);
        for (const hook of hooks) add(at(hook), `${name}'s ${hook.name.text}`, namesIn(hook), { hints: EFFECTS.read });
        // Naming a class makes one of it, and its methods are named by themselves.
        const isApart = each => hooks.includes(each) || (each.parent === node && isOfType(each) && (ast.isFunctionLike(each) || (each.initializer && ast.isFunctionLike(each.initializer))));
        add(own, name, (isShorthand(node) && !isPart) || !initializer ? namesIn(node, false, isApart) : namesIn(initializer, !hints && !ast.isFunctionLike(initializer), isApart), hints && { hints });
      }
      for (const { left, right } of assigned) {
        const name = last(left), id = idOf(symbols.get(name));
        if (id) add(id, name.text, namesIn(right, !ast.isFunctionLike(right)));
      }
      checker.getTypeAtLocation(types).forEach((type, i) => {
        const { name, heritageClauses = [] } = types[i], members = checker.getPropertiesOfType(type), kinds = isInterface(types[i]) ? checker.getTypeOfSymbol(members) : [];
        add(name ? idOf(symbols.get(name)) : at(types[i]), name?.text, [], {
          members: Object.fromEntries(members.filter((_, i) => !kinds[i] || !isPlain(kinds[i])).map(each => [each.name, idOf(each)])),
          bases: heritageClauses.flatMap(({ types }) => types.map(({ expression, typeName }) => idOf(symbols.get(last(expression ?? typeName))))),
          requires: isInterface(types[i]) ? members.filter(({ flags }) => !(flags & SymbolFlags.Optional)).map(({ name }) => name) : undefined,
        });
      });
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

async function run() {
  if (mode === "tsc") return compile(args);
  const config = findConfig(process.cwd());
  if (mode === "hooks") return config && args.length ? checkHooks(config) : compile(["--noEmit"]);
  // App.fn needs TypeScript 7.1.
  const reads = config && parseFloat(require(resolve("typescript/package.json")).version) >= 7.1;
  process.stdout.write(JSON.stringify(reads ? await functions(config) : []));
}

run().catch(error => {
  console.error(error);
  process.exitCode = 1;
});

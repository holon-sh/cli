// Prints the functions of the application in the current directory, and what each of them uses. holon check compares what
// they declare with what they can reach.
const fs = require("node:fs"), p = require("node:path"), { pathToFileURL } = require("node:url");
const { resolve } = require("node:module").createRequire(p.join(process.cwd(), "package.json"));
const EFFECTS = { read: { readOnlyHint: true }, write: { destructiveHint: false }, destructive: { destructiveHint: true } };
const STORES = ["EqualsToken", "BarBarEqualsToken", "QuestionQuestionEqualsToken", "AmpersandAmpersandEqualsToken"];
const HOOKS = ["confirm", "content"], GENERATED = /^(.*\/generated\/holon-sh)\/tools\/([^/]+)\/index\.d\.mts$/;

async function functions(config) {
  const [{ API, SymbolFlags }, ast] = await Promise.all(["sync", "ast"].map(name => import(pathToFileURL(resolve(`typescript/${name}`)))));
  const api = new API({ cwd: process.cwd() }), found = new Map(), configs = new Set([config]);
  const variables = new Set(), passed = [];
  const isDeclared = node => node.name && [ast.isFunctionDeclaration, ast.isVariableDeclaration, ast.isBindingElement, ast.isClassDeclaration, ast.isMethodDeclaration, ast.isPropertyDeclaration, ast.isPropertyAssignment, ast.isShorthandPropertyAssignment, ast.isGetAccessorDeclaration, ast.isSetAccessorDeclaration].some(is => is(node));
  // Such a name is also that of a property: the one it is taken from, or the one it is given to.
  const isShorthand = node => ast.isBindingElement(node) || ast.isShorthandPropertyAssignment(node);
  const isName = node => ast.isIdentifier(node) || (ast.isStringLiteral(node) && (ast.isElementAccessExpression(node.parent) || [node.parent.name, node.parent.propertyName].includes(node)));
  const isMember = node => ast.isPropertyAccessExpression(node) || ast.isElementAccessExpression(node);
  // The name that says what a node is: b in a.b, and a in a[b], where only the running app knows b.
  const last = node => node.name ?? (!ast.isElementAccessExpression(node) ? node : ast.isStringLiteral(node.argumentExpression) ? node.argumentExpression : last(node.expression));
  const named = (node, ...names) => node && isMember(node) && names.includes(last(node).text);
  const isType = node => ast.isTypeNode(node) && !ast.isExpressionWithTypeArguments(node);
  // A library is no place of the app's own: what one part of the app gives it, another part does not get.
  const isPlace = id => id && !/\/node_modules\/|\.d\.[cm]?ts#/.test(id);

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
      const names = [], declared = [], returned = [], types = [];
      (function visit(node, inside) {
        if (isName(node)) names.push(node);
        if (!inside && isDeclared(node)) declared.push(node);
        if (inside && node.name && ast.isObjectLiteralExpression(node.parent)) returned.push(node);
        if (node.name && (ast.isClassDeclaration(node) || ast.isInterfaceDeclaration(node) || (ast.isTypeAliasDeclaration(node) && ast.isTypeLiteralNode(node.type)))) types.push(node);
        node.forEachChild(child => visit(child, inside || ast.isFunctionLike(node)));
      })(file, false);
      const symbols = new Map(checker.getSymbolAtLocation(names).map((symbol, i) => [names[i], symbol]));
      const id = name => {
        const symbol = symbols.has(name) ? symbolOf(name, symbols.get(name)) : undefined, found = idOf(symbol);
        if (symbol?.flags & SymbolFlags.Variable) variables.add(found);
        return found;
      };
      const at = node => {
        const { line, character } = file.getLineAndCharacterOfPosition(node.getStart());
        return `${p.relative(process.cwd(), file.fileName)}:${line + 1}:${character + 1}`;
      };
      const ofSDK = name => /\/holon-sh\//.test(id(name)?.replace(/\/generated\/holon-sh\//, "/"));

      // The tools of a client that a value of the type given names: every one, where only the running app knows the name.
      const toolsOf = (client, given) => {
        const type = checker.getTypeAtLocation(client);
        const texts = given ? (given.isUnionType() ? given.getTypes() : [given]) : [];
        const known = texts.length > 0 && texts.every(each => each.isStringLiteralType());
        return (known ? texts.map(({ value }) => checker.getPropertyOfType(type, value)) : checker.getPropertiesOfType(type)).map(idOf).filter(each => found.get(each)?.hints);
      };

      // Whether a call of b in a.b is one of a library, which may run a or give back what that holds. A tool is none.
      const isGiven = node => ast.isCallExpression(node.parent) && node.parent.expression === node && id(last(node)) && !isPlace(id(last(node))) && !found.has(id(last(node))) && !ofSDK(last(node));

      // Calls use for what a node names. In a.b that is b alone, unless b runs a or gives back what that holds, or a is a
      // getter.
      const visitNames = (root, left, use) => {
        const skipped = new Set();
        (function visit(node) {
          if (skipped.has(node) || left(node) || isType(node)) return;
          if (isDeclared(node) && !isShorthand(node) && isName(node.name)) skipped.add(node.name);
          if (isMember(node)) {
            const { expression } = node, name = last(expression), runs = named(node, "start", "call", "cancel", "update") && ofSDK(last(node));
            if (runs && named(expression, "tools", "tasks")) {
              const call = ast.isCallExpression(node.parent) && !named(node, "cancel", "update") ? node.parent.arguments[0] : undefined;
              toolsOf(expression.expression, call && checker.getTypeOfPropertyOfType(checker.getTypeAtLocation(call), "name")).forEach(each => use(each, node));
            }
            if (ast.isElementAccessExpression(node) && !ast.isStringLiteral(node.argumentExpression) && (ast.isCallExpression(node.parent) || named(node.parent, "start"))) toolsOf(expression, checker.getTypeAtLocation(node.argumentExpression)).forEach(each => use(each, node));
            if (runs && ast.isCallExpression(expression) && named(expression.expression, "task")) use(id(last(expression.expression.expression)), node);
            if (isName(name) && !runs && !isGiven(node) && last(node) !== name && !(symbols.get(name)?.flags & SymbolFlags.Accessor)) skipped.add(name);
          }
          if (symbols.has(node)) use(id(node), node);
          node.forEachChild(visit);
        })(root);
      };

      // Calls use for what a value may be or hold. That is not what it calls, which has run, but what that returns. What a
      // call takes, only a library's function may give back unseen, and not after an await.
      const visitKept = (value, use) => {
        const called = new Set(), own = new Set(), taken = new Map();
        (function visit(node, of, later) {
          taken.set(node, of);
          later ||= ast.isFunctionLike(node);
          if ((ast.isParameterDeclaration(node) || ast.isVariableDeclaration(node)) && symbols.has(node.name)) own.add(idOf(symbols.get(node.name)));
          if ((ast.isCallExpression(node) || ast.isNewExpression(node)) && !later) {
            const name = last(node.expression);
            if (ast.isCallExpression(node)) called.add(name);
            of = [...of, id(name)];
          } else if (ast.isAwaitExpression(node) && ast.isCallExpression(node.expression) && !later) of = [...of, "await"];
          node.forEachChild(child => visit(child, of, later));
        })(value, [], false);
        const isClass = name => ast.isNewExpression(name.parent) && name.parent.expression === name;
        visitNames(value, () => false, (each, node) => {
          if (each && !own.has(each)) use(called.has(node) ? `result ${each}` : each, node, called.has(node) || isClass(node) ? [] : taken.get(node) ?? []);
        });
      };

      // Calls hold for what a node keeps in variables, parameters and properties, and what it returns, as the function owner.
      const visitHolds = (owner, root, left, hold) => {
        const keep = (place, value) => place && visitKept(value, (id, node, of) => hold({ in: place, id, at: at(node), of }));
        (function visit(node, depth) {
          if (left(node) || isType(node)) return;
          if (ast.isVariableDeclaration(node) && node.initializer && !declared.includes(node)) keep(id(node.name), node.initializer);
          if (ast.isFunctionDeclaration(node) && node.name && node !== root) visitNames(node, () => false, (each, name) => hold({ in: id(node.name), id: each, at: at(name) }));
          if (ast.isReturnStatement(node) && node.expression && depth === 1) keep(`result ${owner}`, node.expression);
          if (ast.isArrowFunction(node) && !ast.isBlock(node.body) && depth === 0) keep(`result ${owner}`, node.body);
          if (ast.isBinaryExpression(node) && STORES.some(kind => node.operatorToken.kind === ast.SyntaxKind[kind])) keep(id(last(node.left)), node.right);
          if (ast.isForOfStatement(node) && ast.isVariableDeclarationList(node.initializer)) keep(id(node.initializer.declarations[0].name), node.expression);
          if (ast.isCallExpression(node) || ast.isNewExpression(node)) node.arguments?.forEach((argument, i) => {
            const called = id(last(node.expression));
            keep(called && `given ${called} ${i}`, argument);
            // What a library's method takes, what it is called on may keep.
            if (isMember(node.expression)) keep(id(last(node.expression.expression)), argument);
          });
          if (ast.isObjectLiteralExpression(node)) {
            const type = node.properties.some(each => each.name && !ast.isLiteralExpression(each.initializer ?? each)) && checker.getContextualType(node);
            if (type) for (const { name } of node.properties) {
              const place = name?.text && idOf(checker.getPropertyOfType(type, name.text)), own = name && idOf(symbols.get(name));
              if (place && own && place !== own) hold({ in: place, id: own, at: at(name) });
            }
          }
          node.forEachChild(child => visit(child, ast.isFunctionLike(node) ? depth + 1 : depth));
        })(root, 0);
      };

      const add = (id, name, hints, root, left = () => false) => {
        const each = found.get(id) ?? { id, name, hints, uses: [], holds: [] };
        visitNames(root, left, (id, node) => each.uses.push({ id, at: at(node) }));
        visitHolds(id, root, left, hold => each.holds.push(hold));
        found.set(id, each);
      };
      const values = [];
      for (const node of declared) {
        const own = idOf(symbols.get(node.name)), name = node.name.text, hooks = [];
        if (!own) continue;
        // Naming a class makes one of it, and its other methods are named by themselves.
        const left = node.members?.filter(each => (ast.isFunctionLike(each) && !ast.isConstructorDeclaration(each)) || (each.initializer && ast.isFunctionLike(each.initializer))) ?? [];
        const made = ast.isVariableDeclaration(node) && node.initializer && ast.isCallExpression(node.initializer) && checker.getTypeAtLocation(node.name);
        const brand = made && checker.getTypeOfPropertyOfType(made, "~holon.fn");
        const hints = brand ? EFFECTS[checker.getTypeOfPropertyOfType(brand, "effect").value] : made && checker.getPropertyOfType(made, "~holon.event") ? EFFECTS.read : undefined;
        if (hints) (function visit(given) {
          if (ast.isCallExpression(given)) given.arguments.forEach(visit);
          else if (ast.isObjectLiteralExpression(given)) hooks.push(...given.properties.filter(each => HOOKS.includes(each.name?.text)));
        })(node.initializer);
        const { initializer } = node;
        if (initializer && !hints && !ast.isBindingElement(node) && !ast.isFunctionLike(initializer)) values.push(node);
        else add(own, name, hints, node, each => left.includes(each) || hooks.includes(each));
        for (const hook of hooks) add(at(hook), `${name}'s ${hook.name.text}`, EFFECTS.read, hook);
        const run = node.members?.find(ast.isConstructorDeclaration) ?? (ast.isFunctionLike(node) ? node : node.initializer);
        run?.parameters?.forEach(({ name }, i) => passed.push({ in: id(name), id: `given ${own} ${i}`, at: "" }));
      }
      const addValue = (own, node, value) => {
        const uses = [];
        visitKept(value, (id, name, of) => uses.push({ id, at: at(name), of }));
        found.set(own, { id: own, name: node.name.text, uses, isValue: true });
      };
      for (const node of values) addValue(idOf(symbols.get(node.name)), node, node.initializer);
      // The members of an object that a function makes, which use the variables of that function.
      for (const node of returned) if (symbols.has(node.name)) addValue(idOf(symbols.get(node.name)), node, node.initializer ?? node);
      for (const node of types) {
        const own = id(node.name), members = node.members ?? node.type.members;
        const taken = members.find(ast.isConstructorDeclaration)?.parameters.filter(each => each.modifiers?.length) ?? [];
        found.set(own, {
          uses: [], holds: [], ...found.get(own), id: own, name: node.name.text, abstract: !ast.isClassDeclaration(node),
          members: Object.fromEntries([...members, ...taken].filter(each => each.name?.text).map(({ name }) => [name.text, idOf(symbols.get(name))])),
          optional: members.filter(each => each.postfixToken?.kind === ast.SyntaxKind.QuestionToken).map(({ name }) => name?.text),
          bases: (node.heritageClauses ?? []).flatMap(({ types }) => types.map(({ expression, typeName }) => id(last(expression ?? typeName)))),
        });
      }
      add(`${file.fileName} as the app starts`, "", undefined, file, ast.isFunctionLike);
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
  found.set("parameters", { id: "parameters", name: "", uses: [], holds: passed });
  // A variable of a function has an id of its own, which only other values name: the function is followed by what it names.
  const own = id => (variables.has(id) && !found.has(id) ? `held ${id}` : id);
  const resolved = id => {
    const called = /^result (.*)$/.exec(id)?.[1], of = called && found.get(called);
    return !called ? own(id) : of?.members ? called : of?.hints || !isPlace(called) ? undefined : id;
  };
  const isKept = ({ of = [] }) => !of.some(called => called === "await" || found.has(called));
  for (const each of found.values()) {
    each.uses = each.uses.filter(isKept).map(use => ({ ...use, id: each.isValue ? resolved(use.id) : use.id })).filter(({ id }) => id);
    each.holds = (each.holds ?? []).filter(hold => isPlace(hold.in) && isKept(hold)).map(hold => ({ ...hold, id: resolved(hold.id), in: own(hold.in) })).filter(({ id }) => id);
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

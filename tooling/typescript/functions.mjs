// Reads the signatures of an application's functions from their types, with the application's own TypeScript: each
// function's description from its doc comment, and its parameter and result as JSON Schema.
import { existsSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { dirname, join } from "node:path";
import { pathToFileURL } from "node:url";

// What JSON cannot carry, by the name of its type.
const unsendable = new Set(["Date", "Map", "Set", "WeakMap", "WeakSet", "Promise", "RegExp", "Error", "Function", "Symbol", "URL", "Blob", "File", "ArrayBuffer", "Uint8Array", "Buffer"]);
const constraints = { minimum: Number, maximum: Number, minLength: Number, maxLength: Number, minItems: Number, maxItems: Number, pattern: String, format: String };

const findUp = (directory, name) => {
  for (; ; directory = dirname(directory)) {
    if (existsSync(join(directory, name))) return join(directory, name);
    if (dirname(directory) === directory) return undefined;
  }
};

/** The module the generated clients hold an application's signatures in. */
export const moduleText = functions => `import { bind } from "holon-sh/app";\nexport const { defineApp, addFunctions } = bind(${JSON.stringify(functions)});\n`;

// An entry that takes defineApp or addFunctions from its generated clients is one whose functions are read here.
const generated = /import\s*(?:type\s*)?\{[^}]*\b(?:defineApp|addFunctions)\b[^}]*\}\s*from\s*["'](?:#holon-sh|[^"']*generated\/holon-sh[^"']*)["']/;

/**
 * The signatures of the functions an entry gives to defineApp or addFunctions, by name, or undefined when it imports
 * neither from its generated clients. Throws, naming each, when a function's types say something JSON Schema cannot.
 */
export async function derive(root, entry) {
  const file = join(root, entry);
  if (!/\.[mc]?tsx?$/.test(file) || !generated.test(readFileSync(file, "utf8"))) return undefined;
  const require = createRequire(join(root, "package.json"));
  let api, ast;
  try {
    [api, ast] = await Promise.all(["typescript/sync", "typescript/ast"].map(name => import(pathToFileURL(require.resolve(name)).href)));
  } catch {
    throw new Error("reading functions from their types needs TypeScript 7 or later among the application's dependencies");
  }
  const config = findUp(root, "tsconfig.json");
  if (!config) throw new Error("reading functions from their types needs a tsconfig.json here or in a parent directory");
  const { API, TypeFlags, SignatureKind, SymbolFlags } = api;
  const client = new API({ cwd: root });
  try {
    const project = client.createSnapshot({ openProjects: [config] }).getConfiguredProject(config);
    const source = project?.program.getSourceFile(file);
    if (!source) throw new Error(`${entry} is not among the files of ${config}`);
    const { checker } = project;
    const refused = [];
    // The functions are the second argument of each call, written out there or as a constant of this module.
    const lists = [];
    const listed = argument => {
      let node = argument;
      if (node && ast.isIdentifier(node)) {
        const declaration = checker.getSymbolAtLocation(node)?.valueDeclaration?.resolve(project);
        node = declaration && ast.isVariableDeclaration(declaration) ? declaration.initializer : undefined;
      }
      while (node && (ast.isAsExpression(node) || ast.isSatisfiesExpression(node) || ast.isParenthesizedExpression(node))) node = node.expression;
      return node && ast.isObjectLiteralExpression(node) ? node : undefined;
    };
    (function visit(node) {
      if (ast.isCallExpression(node) && ast.isIdentifier(node.expression) && (node.expression.text === "defineApp" || node.expression.text === "addFunctions")) {
        const list = listed(node.arguments[1]);
        if (list) lists.push(list);
        else refused.push(`${node.expression.text}: takes its functions as an object that lists each by name, written in the call or as a constant: { greet, remove }`);
      }
      node.forEachChild(visit);
    })(source);
    if (!lists.length && !refused.length) throw new Error(`${entry} imports defineApp or addFunctions and calls neither: the functions an app offers are read from that call, in this file`);

    const documented = symbol => {
      const reported = symbol?.getDocumentationComment(checker).trim();
      if (reported || !symbol) return reported ?? "";
      // A doc comment on the same line as what it documents is not reported, so it is read from the source.
      const node = (symbol.valueDeclaration ?? symbol.declarations[0])?.resolve(project);
      const comment = node?.getFullText().slice(0, node.getLeadingTriviaWidth()).match(/\/\*\*((?:[^*]|\*(?!\/))*)\*\/\s*$/);
      return comment ? comment[1].split("\n").map(line => line.replace(/^\s*\*? ?/, "")).filter(line => !line.startsWith("@")).join(" ").trim() : "";
    };
    const tagged = symbol => Object.fromEntries((symbol.getJsDocTags(checker) ?? []).map(({ name, text }) => [name, (Array.isArray(text) ? text.map(part => part.text).join("") : text ?? "").trim()]));

    const visiting = new Set();
    function schemaOf(type, where) {
      const refuse = why => (refused.push(`${where}: ${why}`), {});
      const { flags } = type;
      if (flags & TypeFlags.Any) return refuse("any says nothing; name the type");
      if (flags & TypeFlags.Unknown) return refuse("unknown says nothing; name the type");
      if (flags & (TypeFlags.StringLiteral | TypeFlags.NumberLiteral | TypeFlags.BooleanLiteral)) return { const: type.value };
      if (flags & (TypeFlags.String | TypeFlags.TemplateLiteral)) return { type: "string" };
      if (flags & TypeFlags.Number) return { type: "number" };
      if (flags & TypeFlags.Boolean) return { type: "boolean" };
      if (flags & TypeFlags.Null) return { type: "null" };
      if (flags & TypeFlags.Union) {
        const members = type.getTypes().filter(member => !(member.flags & TypeFlags.Undefined)).map(member => schemaOf(member, where));
        const values = members.filter(member => "const" in member).map(member => member.const);
        const boolean = values.includes(true) && values.includes(false);
        const literals = values.filter(value => !(boolean && typeof value === "boolean"));
        const merged = [...(boolean ? [{ type: "boolean" }] : []), ...(literals.length > 1 ? [{ enum: literals }] : literals.map(value => ({ const: value }))), ...members.filter(member => !("const" in member))];
        return merged.length === 1 ? merged[0] : { anyOf: merged };
      }
      if (flags & TypeFlags.TypeParameter) return refuse("a type parameter is not a type a caller can send");
      if (!(flags & (TypeFlags.Object | TypeFlags.Intersection))) return refuse(`${checker.typeToString(type)} has no JSON Schema`);
      if (checker.isArrayType(type)) return { type: "array", items: schemaOf(checker.getTypeArguments(type)[0], `${where}[]`) };
      if (checker.isTupleType(type)) return refuse("a tuple is not supported yet; use an object with named members");
      const name = type.getSymbol()?.name;
      if (unsendable.has(name)) return refuse(`${name} is not JSON; send what it is made from`);
      if (checker.getSignaturesOfType(type, SignatureKind.Call).length) return refuse("a function is not JSON");
      if (visiting.has(type.id)) return refuse("a type that contains itself is not supported yet");
      visiting.add(type.id);
      const properties = {}, required = [];
      for (const property of checker.getPropertiesOfType(type)) {
        const schema = schemaOf(checker.getTypeOfSymbol(property), `${where}.${property.name}`);
        const description = documented(property);
        for (const [tag, text] of Object.entries(tagged(property))) {
          if (tag === "integer" && schema.type === "number") schema.type = "integer";
          else if (constraints[tag]) schema[tag] = constraints[tag](text);
        }
        properties[property.name] = { ...(description && { description }), ...schema };
        if (!(property.flags & SymbolFlags.Optional)) required.push(property.name);
      }
      const [index] = checker.getIndexInfosOfType(type);
      visiting.delete(type.id);
      // Record<string, never> is how an object with no members is written.
      const more = index && !(index.valueType.flags & TypeFlags.Never) ? schemaOf(index.valueType, `${where}[key]`) : false;
      return { type: "object", properties, ...(required.length && { required }), additionalProperties: more };
    }

    const functions = {};
    for (const property of lists.flatMap(list => [...list.properties])) {
      const shorthand = ast.isShorthandPropertyAssignment(property);
      if (!shorthand && !ast.isPropertyAssignment(property)) {
        refused.push("an app's functions: list each function by name, without spreads or methods");
        continue;
      }
      const name = property.name.text;
      const value = shorthand ? property.name : property.initializer;
      let symbol = shorthand ? checker.getShorthandAssignmentValueSymbol(property) : ast.isIdentifier(value) ? checker.getSymbolAtLocation(value) : checker.getSymbolAtLocation(property.name);
      if (symbol && symbol.flags & SymbolFlags.Alias) symbol = checker.getAliasedSymbol(symbol);
      const type = checker.getTypeAtLocation(value);
      const signatures = checker.getSignaturesOfType(type, SignatureKind.Call);
      if (signatures.length !== 1) {
        refused.push(`${name}: ${signatures.length ? "a function with overloads has no one signature" : "not a function"}`);
        continue;
      }
      const [signature] = signatures;
      const description = documented(symbol) || documented(type.getSymbol());
      if (!description) refused.push(`${name}: needs a doc comment, which is what a model reads to choose it`);
      const signed = { description };
      if (signature.parameters.length) {
        const input = schemaOf(checker.getParameterType(signature, 0), `${name} input`);
        if (input.type === "object") signed.inputSchema = input;
        else if (!refused.some(line => line.startsWith(`${name} input`))) refused.push(`${name} input: a function takes one object of named arguments`);
      }
      const returned = checker.getAwaitedType(checker.getReturnTypeOfSignature(signature));
      const parts = returned.flags & TypeFlags.Union ? returned.getTypes() : [returned];
      const something = parts.filter(part => !(part.flags & (TypeFlags.Void | TypeFlags.Undefined)));
      // Text, nothing, or either: no output schema. Anything else is an object, every time.
      const textual = something.every(part => part.flags & (TypeFlags.String | TypeFlags.StringLiteral | TypeFlags.TemplateLiteral));
      // Text is sent as it is. A function typed as returning nothing sends nothing, whatever it returns.
      if (textual && something.length) signed.text = true;
      if (!textual) {
        const output = something.length === parts.length ? schemaOf(returned, `${name} result`) : {};
        if (something.length !== parts.length) refused.push(`${name} result: may be nothing, which its callers cannot tell from a failure; return the object every time, or throw a ToolError`);
        else if (output.type === "object") signed.outputSchema = output;
        else if (!refused.some(line => line.startsWith(`${name} result`))) refused.push(`${name} result: a function returns an object, text or nothing`);
      }
      if (name in functions && JSON.stringify(functions[name]) !== JSON.stringify(signed)) refused.push(`${name}: names two different functions`);
      functions[name] = signed;
    }
    if (refused.length) throw new Error(`cannot read these from their types:\n${refused.map(line => `  ${line}`).join("\n")}`);
    return functions;
  } finally {
    client.close();
  }
}

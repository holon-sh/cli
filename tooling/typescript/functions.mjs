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

/**
 * The signatures of the functions an entry gives to defineApp, by name, or undefined when it defines no app that way.
 * Throws, naming each, when a function's types say something JSON Schema cannot.
 */
export async function derive(root, entry) {
  const file = join(root, entry);
  if (!/\.[mc]?tsx?$/.test(file) || !/\bdefineApp\s*\(/.test(readFileSync(file, "utf8"))) return undefined;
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
    const exported = source.statements.find(statement => ast.isExportAssignment(statement));
    const call = exported && ast.isCallExpression(exported.expression) && ast.isIdentifier(exported.expression.expression) && exported.expression.expression.text === "defineApp" ? exported.expression : undefined;
    if (!call) return undefined;
    const given = call.arguments[1];
    if (!given || !ast.isObjectLiteralExpression(given)) throw new Error("defineApp takes its functions as an object that lists each by name: defineApp(info, { greet, remove })");

    const refused = [];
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
        if (members.length && members.every(member => "const" in member)) {
          const values = members.map(member => member.const);
          return values.length === 2 && values.includes(true) && values.includes(false) ? { type: "boolean" } : { enum: values };
        }
        return members.length === 1 ? members[0] : { anyOf: members };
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
      return { type: "object", properties, ...(required.length && { required }), additionalProperties: index ? schemaOf(index.valueType, `${where}[key]`) : false };
    }

    const functions = {};
    for (const property of given.properties) {
      const shorthand = ast.isShorthandPropertyAssignment(property);
      if (!shorthand && !ast.isPropertyAssignment(property)) {
        refused.push("defineApp's functions: list each function by name, without spreads or methods");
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
      if (!(returned.flags & (TypeFlags.Void | TypeFlags.Undefined | TypeFlags.String))) {
        const output = schemaOf(returned, `${name} result`);
        if (output.type === "object") signed.outputSchema = output;
        else if (!refused.some(line => line.startsWith(`${name} result`))) refused.push(`${name} result: a function returns an object, text or nothing`);
      }
      functions[name] = signed;
    }
    if (refused.length) throw new Error(`cannot read these from their types:\n${refused.map(line => `  ${line}`).join("\n")}`);
    return functions;
  } finally {
    client.close();
  }
}

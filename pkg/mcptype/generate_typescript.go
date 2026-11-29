package mcptype

import (
	"context"
	"fmt"

	"github.com/holon-sh/protocol"
)

// bindingTypes declares the generated factory over the runtime's own binding and option types, so a
// consumer's object literals are checked against the installed runtime rather than a copy of it.
const bindingTypes = `export type { EndpointBinding, CreateOptions };
export declare function createApps<K extends keyof Inputs>(bindings: { [A in K]: EndpointBinding }, options?: CreateOptions): Pick<Apps,K>;
`

// TypeScriptModule is the generated clients' module, beside its declarations in index.d.mts. Its .mjs
// keeps it an ES module in a CommonJS project.
const TypeScriptModule = "index.mjs"

const TypeScriptDeclarations = "index.d.mts"

const eventTypes = "export type Events = { readonly [A in keyof EventArguments]: { [K in keyof EventArguments[A]]: { arguments: EventArguments[A][K]; data: K extends keyof EventData[A] ? EventData[A][K] : unknown } } };\n"

// runtimes are the modules each TypeScript target's clients import their runtime and its declarations from.
var runtimes = map[string]string{"node": quoted("holon-sh/runtime"), "browser": quoted("holon-ui/runtime")}

func generateTypeScriptPackage(ctx context.Context, request generateRequest, catalogs map[string]catalog) (map[string]string, error) {
	// Resources take names that tools left free, in the same declarations.
	names := newNameAllocator()
	tools := generateTypeScript(catalogs, names, [4]string{"Inputs", "Outputs", "InputTypes", "OutputTypes"})
	if request.OwnTools != nil {
		tools += generateTypeScript(map[string]catalog{request.Own: request.own}, names, [4]string{"OwnInputs"})
	}
	catalogs, err := compileCatalogs(ctx, request, func(c contract) map[string]contractTool { return c.Resources }, false)
	if err != nil {
		return nil, err
	}
	resources := generateTypeScript(catalogs, names, [4]string{1: "Resources"})
	catalogs, err = compileCatalogs(ctx, request, func(c contract) map[string]contractTool { return c.Events }, false)
	if err != nil {
		return nil, err
	}
	events := generateTypeScript(catalogs, names, [4]string{"EventArguments", "EventData"}) + eventTypes
	runtime := runtimes[request.Target]
	types, apps := "ToolClient, EndpointBinding, CreateOptions", "export type Apps = { readonly [A in keyof Inputs]: ToolClient<Inputs[A], Outputs[A], Resources[A], Events[A]> }"
	bound := fmt.Sprintf("const [identity, contracts] = JSON.parse(%s);\nexport function createApps(bindings,options){return bindApps(identity,contracts,bindings,options)}\n", quoted(string(encode([]Value{request.caller(), request.contracts}))))
	imports, module, declarations := "bindApps", bound, ""
	if request.Target == "node" {
		types += ", ToolCall"
		created := "create(identity, contracts)"
		imports = "createApps as create, bindApps"
		if own := quoted(request.Own); request.OwnTools != nil {
			types += ", OwnClient"
			apps += fmt.Sprintf(" & { readonly %s: OwnClient<OwnInputs[%s]> }", own, own)
			created = fmt.Sprintf("Object.freeze({ __proto__: null, ...create(identity, contracts), %s: ownClient(%s) })", own, own)
			imports += ", ownClient"
		}
		module += "export const apps = " + created + ";\n"
		declarations = "export type { ToolCall };\nexport declare const apps: Apps;\n"
	} else if own := quoted(request.Own); request.Own != "" {
		imports += ", connect as open"
		module += fmt.Sprintf("export const connect = options => open({ identity, contracts, own: %s, endpoint: %s }, options);\n", own, quoted(protocol.AppPath(request.App)))
		declarations = fmt.Sprintf("export declare const connect: import(%s).Connect<Apps[%s]>;\n", runtime, own)
	}
	header := fmt.Sprintf("import type { %s } from %s;\nexport { ToolCallError } from %s;\n%s%s%s\n%s;\n", types, runtime, runtime, tools, resources, events, apps)
	return map[string]string{
		TypeScriptModule:       fmt.Sprintf("import { %s } from %s;\nexport { ToolCallError } from %s;\n%s", imports, runtime, runtime, module),
		TypeScriptDeclarations: header + declarations + bindingTypes,
	}, nil
}

package typegen

import (
	"fmt"
	"maps"
	"slices"

	flong "github.com/holon-sh/flong/go"
	"github.com/holon-sh/protocol"
)

const (
	typeScriptModule       = "index.mjs"
	typeScriptDeclarations = "index.d.mts"
)

type typeScriptEntry struct {
	Index    int
	Alias    string
	Prepared bool
	Kinds    []string
}

func (e typeScriptEntry) Type(kind, name string) string {
	if !slices.Contains(e.Kinds, kind) {
		return "{}"
	}
	return fmt.Sprintf("%s%d.%s", kind, e.Index, name)
}

var typeScriptIndex = parseTemplate(`import { bindApps
{{- if not .Page}}, createApps as create{{else if .Own}}, connect as open{{end}} } from "{{.Runtime}}";
{{range $app := .Apps}}{{if not .Prepared}}{{range .Kinds}}import { tools as {{.}}{{$app.Index}} } from "./{{.}}/{{$app.Alias}}/index.mjs";
{{end}}{{end}}{{end}}export { ToolCallError } from "{{.Runtime}}";
const identity = {{literal .Identity}};
const requires = {
{{range $app := .Apps}}{{if not .Prepared}}  {{literal .Alias}}: { {{range $i, $kind := .Kinds}}{{if $i}}, {{end}}{{$kind}}: {{$kind}}{{$app.Index}}{{end}} },
{{end}}{{end}}};
{{if not .Page}}export const apps = create(identity, requires{{with .Own}}, {{literal .}}{{end}});
{{else if .Own}}export const connect = options => open({ identity, own: {{literal .Own}}, contract: requires[{{literal .Own}}], endpoint: {{literal .Endpoint}} }, options);
{{end}}export const createApps = (bindings, options) => bindApps(identity, requires, bindings, options);
`)

var typeScriptTypes = parseTemplate(`import type { {{if not .Page}}OwnClient, ToolCall, {{else if .Own}}Connect, {{end}}CreateOptions, EndpointBinding, ToolClient } from "{{.Runtime}}";
{{range $app := .Apps}}{{range .Kinds}}import type * as {{.}}{{$app.Index}} from "./{{.}}/{{$app.Alias}}/index.mjs";
{{end}}{{end}}export { ToolCallError } from "{{.Runtime}}";
export type { CreateOptions, EndpointBinding{{if not .Page}}, ToolCall{{end}} };
export type Apps = {
{{range .Apps}}  readonly {{literal .Alias}}: {{if .Prepared}}OwnClient<{{.Type "tools" "Inputs"}}>
{{- else}}ToolClient<{{.Type "tools" "Inputs"}}, {{.Type "tools" "Outputs"}}, {{.Type "resources" "Outputs"}}, {{.Type "events" "Inputs"}}, {{.Type "events" "Outputs"}}>{{end}};
{{end}}};
export type Inputs = { {{range .Apps}}{{literal .Alias}}: {{.Type "tools" "Inputs"}}; {{end}}};
export type Outputs = { {{range .Apps}}{{literal .Alias}}: {{.Type "tools" "Outputs"}}; {{end}}};
export type InputTypes = { {{range .Apps}}{{literal .Alias}}: {{.Type "tools" "InputTypes"}}; {{end}}};
export type OutputTypes = { {{range .Apps}}{{literal .Alias}}: {{.Type "tools" "OutputTypes"}}; {{end}}};
export type Resources = { {{range .Apps}}{{literal .Alias}}: {{.Type "resources" "Outputs"}}; {{end}}};
{{if not .Page}}export declare const apps: Apps;
{{else if .Own}}export declare const connect: Connect<Apps[{{literal .Own}}]>;
{{end}}export declare function createApps<K extends {{if or .Page (not .Own)}}keyof Apps{{else}}Exclude<keyof Apps, {{literal .Own}}>{{end}}>(bindings: { [A in K]: EndpointBinding }, options?: CreateOptions): Pick<Apps, K>;
`)

func typeScriptSlot(target string, identity Identity, app, own string, contracts map[string]*Contract) (map[string][]byte, error) {
	slot := newSlotFiles(target)
	var apps []typeScriptEntry
	for i, alias := range slices.Sorted(maps.Keys(contracts)) {
		entry := typeScriptEntry{Index: i, Alias: alias, Prepared: target == TargetTS && alias == own}
		for j, tools := range contracts[alias].lists() {
			if j != toolKind && (len(tools) == 0 || entry.Prepared) {
				continue
			}
			kind := kinds[j].name + "s"
			list := fmt.Sprintf("the %s of alias %s", kind, alias)
			generated, err := generate(flong.TargetTypeScript, alias, list, tools)
			if err != nil {
				return nil, err
			}
			if entry.Prepared {
				delete(generated, typeScriptModule)
			}
			if err := slot.place(kind+"/"+alias, list, generated); err != nil {
				return nil, err
			}
			entry.Kinds = append(entry.Kinds, kind)
		}
		apps = append(apps, entry)
	}
	index := struct {
		Page                   bool
		Runtime, Own, Endpoint string
		Identity               Identity
		Apps                   []typeScriptEntry
	}{target == TargetUI, NodePackages[target] + "/runtime", own, protocol.AppPath(app), identity, apps}
	slot.write(typeScriptModule, typeScriptIndex, index)
	slot.write(typeScriptDeclarations, typeScriptTypes, index)
	return slot.files, nil
}

func PageClients(identity Identity, app, own string, contracts map[string]*Contract) (map[string][]byte, error) {
	return typeScriptSlot(TargetUI, identity, app, own, contracts)
}

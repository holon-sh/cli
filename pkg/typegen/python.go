package typegen

import (
	"maps"
	"regexp"
	"slices"
	"strings"

	flong "github.com/holon-sh/flong/go"
)

const pythonModule = "__init__.py"

var pythonKeywords = []string{"and", "as", "assert", "async", "await", "break", "class", "continue", "def", "del", "elif", "else", "except", "finally", "for", "from", "global", "if", "import", "in", "is", "lambda", "nonlocal", "not", "or", "pass", "raise", "return", "try", "while", "with", "yield"}

var pythonClass = regexp.MustCompile(`(?m)^class (\w+):\n    def __init__\(self, caller: Caller\)`)

const pythonUnlisted = `class _Unlisted:
    def __getattr__(self, name: str) -> "_Unlisted":
        return self

    def __call__(self, *arguments: object, **named: object) -> "_Unlisted":
        return self
`

const pythonEmpty = pythonUnlisted + `

apps = create_apps = Apps = Inputs = Outputs = InputTypes = OutputTypes = _Unlisted()
`

type pythonEntry struct{ Package, Alias, Class, Events string }

var pythonIndex = parseTemplate(`from collections.abc import Mapping as _Mapping
from typing import TypeAlias as _TypeAlias

from holon.client import App as _App
from holon.client import Binding as _Binding
{{if .Eventless}}from holon.client import NoEvents as _NoEvents
{{end}}{{if .Own.Class}}from holon.client import Own as _Own
{{end}}
{{range .Packages}}from . import {{.}} as _{{.}}
{{end}}{{if and .Own.Alias (not .Own.Class)}}

` + pythonUnlisted + `{{end}}

class _Apps:
    def __init__(self, bindings: _Mapping[str, _Binding] | None = None) -> None:
{{with .Apps}}        identity = {{literal $.Identity}}
{{range .}}        self.{{.Package}} = _App(identity, {{literal .Alias}}, _{{.Package}}.{{.Class}}, {{.Events}}, bindings)
{{end}}{{end}}{{if .Own.Class}}        self.{{.Own.Package}} = _Own({{literal .Own.Alias}}, _{{.Own.Package}}.{{.Own.Class}})
{{else if .Own.Alias}}        self.{{.Own.Package}} = _Unlisted()
{{else if not .Apps}}        pass
{{end}}

apps = _Apps()


def create_apps(bindings: _Mapping[str, _Binding]) -> _Apps:
    return _Apps(bindings)


class Apps:
{{range .Apps}}    {{.Package}}: _TypeAlias = _App[_{{.Package}}.{{.Class}}, {{.Events}}]
{{else}}    pass
{{end}}{{range $types := .Types}}

class {{$types}}:
{{range $.Apps}}    {{.Package}}: _TypeAlias = _{{.Package}}.{{$types}}
{{else}}    pass
{{end}}{{end}}`)

func pythonPackage(alias string) string {
	name := strings.ReplaceAll(alias, "-", "_")
	if slices.Contains(pythonKeywords, name) {
		name += "_"
	}
	return name
}

func (s slotFiles) pythonClient(directory, name, list string, tools []Tool) (string, error) {
	generated, err := generate(flong.TargetPython, name, list, tools)
	if err != nil {
		return "", err
	}
	class, err := declared(pythonClass, generated[pythonModule], list)
	if err != nil {
		return "", err
	}
	return class, s.place(directory, list, generated)
}

func pythonSlot(identity Identity, own string, unread bool, contracts map[string]*Contract) (map[string][]byte, error) {
	slot := newSlotFiles(TargetPy)
	index := struct {
		Identity        Identity
		Apps            []pythonEntry
		Own             pythonEntry
		Eventless       bool
		Packages, Types []string
	}{Identity: identity, Types: []string{"Inputs", "Outputs", "InputTypes", "OutputTypes"}}
	for _, alias := range slices.Sorted(maps.Keys(contracts)) {
		entry, contract := pythonEntry{Package: pythonPackage(alias), Alias: alias, Events: "_NoEvents"}, contracts[alias]
		if alias == own && unread {
			index.Own = entry
			continue
		}
		var err error
		if entry.Class, err = slot.pythonClient(entry.Package, alias, "the tools of alias "+alias, contract.Tools); err != nil {
			return nil, err
		}
		if alias == own {
			index.Own = entry
			continue
		}
		if events := contract.lists()[eventKind]; len(events) != 0 {
			directory := entry.Package + "_events"
			class, err := slot.pythonClient(directory, alias+"-events", "the events of alias "+alias, events)
			if err != nil {
				return nil, err
			}
			entry.Events = "_" + directory + "." + class
		} else {
			index.Eventless = true
		}
		index.Apps = append(index.Apps, entry)
	}
	index.Packages = slices.Sorted(maps.Keys(slot.lists))
	slot.write(pythonModule, pythonIndex, index)
	return slot.files, nil
}

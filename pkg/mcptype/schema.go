package mcptype

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// shape is one schema's type with the named types from its definitions and $defs sections, and
// the types to declare with it: as parsed, the recursive types it mentions; once shared, every type
// rendered by name that its binding uses first here.
type shape struct {
	value    typ
	named    []field
	declared []*declaration
}

// nameDeclarations names each declaration of a binding's tools after its contents, so that a name
// never depends on which tools share it. Inputs and outputs are named apart, each as the binding's
// name, Input or Output, and the declaration's label. Declarations with one label take it in the
// order of their keys, the second and later ones with a number.
func nameDeclarations(names nameAllocator, binding string, tools catalog) {
	var inputs, outputs []*declaration
	for _, tool := range tools {
		inputs = append(inputs, tool.input.declared...)
		outputs = append(outputs, tool.output.declared...)
	}
	bindingName := typeIdentifier(binding)
	for _, group := range []struct {
		direction string
		refs      []*declaration
	}{{"Input", inputs}, {"Output", outputs}} {
		slices.SortFunc(group.refs, func(a, b *declaration) int { return cmp.Or(cmp.Compare(a.label, b.label), cmp.Compare(a.key, b.key)) })
		prefix := bindingName + group.direction
		for _, ref := range group.refs {
			ref.name = names.unique(prefix + typeIdentifier(ref.label))
		}
	}
}

// declaration is a type rendered by name: one that refers to itself, which only a declared name can
// express, a type that a definition or title names, or an object that several places in a binding's
// inputs or outputs share.
type declaration struct {
	value  typ
	cyclic bool
	// definition is the name of the definition or title it is declared from, if any.
	definition string
	// Once shared, label names the type by its contents within its binding's inputs or outputs, and
	// key spells them.
	label, key string
	name       string // Assigned by nameDeclarations.
}

type typeKind uint8

const (
	kindUnknown typeKind = iota
	kindNever
	kindString
	kindInteger
	kindNumber
	kindBoolean
	kindNull
	kindLiteral
	kindArray
	kindTuple
	kindObject
	kindUnion
	kindIntersection
	kindDeclared
	kindFile
)

// typ is the type a schema describes.
type typ struct {
	kind       typeKind
	literal    Value        // kindLiteral
	min        int          // kindTuple: required prefix length
	fields     []field      // kindObject, by name
	definition string       // The definition or title that names it, until shared
	extra      extra        // kindTuple rest, kindObject additional properties
	items      []typ        // kindArray item, kindTuple prefix, kindUnion, kindIntersection
	ref        *declaration // kindDeclared
}

type extraKind uint8

// extraKind is what a schema says of properties or items beyond the named ones.
const (
	extraImplicit extraKind = iota // Nothing: a tuple takes any rest, and an object is free-form.
	extraClosed                    // None.
	extraOpen                      // A schema for them.
)

type extra struct {
	kind      extraKind
	value     *typ // extraOpen
	recursive bool // extraOpen: value mentions a recursive type
}

type field struct {
	name     string
	value    typ
	required bool
}

// objectType is the type of an object schema. One that names fields without declaring a schema for
// others is closed, since the generated types take the named fields to be all there are: a
// misspelled argument fails excess-property checks rather than reaching a server that ignores it,
// and a result keeps its fields under Omit, which an index signature would reduce to unknown. An
// implicit object therefore names no fields.
func objectType(fields []field, extra extra) typ {
	if len(fields) > 0 && extra.kind == extraImplicit {
		extra.kind = extraClosed
	}
	return typ{kind: kindObject, fields: fields, extra: extra}
}

func parseShape(ctx context.Context, schema Object, files bool) (shape, error) {
	parser := &parser{ctx: ctx, root: schema, files: files, references: map[string]*schemaReference{}}
	value, err := parser.reference("#", 0)
	if err != nil {
		return shape{}, err
	}
	result := shape{value: value}
	sections := [...]string{"definitions", "$defs"}
	named := map[string]struct{}{}
	for _, section := range sections {
		definitions, _ := schema[section].(Object)
		for name := range definitions {
			named[name] = struct{}{}
		}
	}
	for _, name := range sortedKeys(named) {
		result.named = append(result.named, field{name: name, required: true})
	}
	for _, section := range sections {
		definitions, _ := schema[section].(Object)
		for i, member := range result.named {
			if _, ok := definitions[member.name]; !ok {
				continue
			}
			pointer := "#/" + section + "/" + escapePointerToken.Replace(member.name)
			if result.named[i].value, err = parser.reference(pointer, 0); err != nil {
				return shape{}, err
			}
		}
	}
	var recursive []string
	for name, ref := range parser.references {
		if ref.value.kind == kindDeclared {
			recursive = append(recursive, name)
		}
	}
	slices.Sort(recursive)
	for _, name := range recursive {
		result.declared = append(result.declared, parser.references[name].value.ref)
	}
	return result, nil
}

func byName(a, b field) int { return strings.Compare(a.name, b.name) }

var escapePointerToken = strings.NewReplacer("~", "~0", "/", "~1")

const schemaDepthLimit = 128

// The parser owns a graph for one schema. Edges use the original reference string, so equivalent
// JSON Pointer spellings keep their own declarations and cycle membership.
type parser struct {
	ctx        context.Context
	root       Value
	files      bool
	references map[string]*schemaReference
	open       []*schemaReference // References awaiting a strongly connected component.
	deepest    int                // Deepest parse in the current expansion.
	mentions   int                // Times a recursive type has been named.
}

type referenceState uint8

const (
	referenceUnchecked referenceState = iota
	referenceTarget
	referenceAlias
	referenceSelfDefined
	referenceExpanding
)

type schemaReference struct {
	target Value
	err    error

	state      referenceState
	stackIndex int // One-based position on the component stack, or zero.

	value typ
	span  int // Number of parse levels in a reusable inline value, or zero.
}

// resolve looks up each pointer once. Its error is reported only if parsing actually uses it.
func (p *parser) resolve(name string) *schemaReference {
	if ref := p.references[name]; ref != nil {
		return ref
	}
	ref := &schemaReference{}
	path, local := strings.CutPrefix(name, "#")
	if !local {
		ref.err = fmt.Errorf("external schema reference is unsupported: %s", name)
	} else if target, ok := pointer(p.root, path); ok {
		ref.target = target
	} else {
		ref.err = fmt.Errorf("unresolved schema reference: %s", name)
	}
	p.references[name] = ref
	return ref
}

// reference inlines a target unless it reaches itself through an array or object, in which case
// it is declared once and every mention of it names that declaration.
func (p *parser) reference(name string, depth int) (typ, error) {
	ref := p.resolve(name)
	if ref.err != nil {
		return typ{}, ref.err
	}
	if ref.state == referenceExpanding && ref.value.kind != kindDeclared {
		ref.value = typ{kind: kindDeclared, ref: &declaration{cyclic: true}}
		ref.span = 0
	}
	if ref.value.kind == kindDeclared {
		p.mentions++
		return ref.value, nil
	}
	if ref.state == referenceUnchecked {
		p.connectReferences(ref)
	}
	if ref.state == referenceSelfDefined {
		return typ{kind: kindUnknown}, nil
	}
	if peak := depth + ref.span - 1; ref.span != 0 && peak <= schemaDepthLimit {
		p.deepest = max(p.deepest, peak)
		return ref.value, p.ctx.Err()
	}
	state := ref.state
	if state == referenceTarget {
		ref.state = referenceExpanding
	}
	before, outerDepth := p.mentions, p.deepest
	p.deepest = depth
	value, err := p.parse(ref.target, depth)
	peak := p.deepest
	p.deepest = max(outerDepth, peak)
	ref.state = state
	if err != nil {
		return typ{}, err
	}
	if state == referenceTarget {
		value.definition = cmp.Or(definitionName(name), value.definition)
	}
	if ref.value.kind == kindDeclared {
		declared := ref.value.ref
		declared.definition, value.definition = value.definition, ""
		declared.value = value
		return ref.value, nil
	}
	// An expansion that reached neither a declaration nor the depth cutoff is independent of the
	// caller's active references. Its containers can be shared until the compiler rewrites them.
	if p.mentions == before && peak <= schemaDepthLimit {
		ref.value, ref.span = value, peak-depth+1
	}
	return value, nil
}

// definitionName is the name a reference gives its target: its key in the root's definitions or
// $defs section, if it is one.
func definitionName(reference string) string {
	for _, section := range []string{"#/definitions/", "#/$defs/"} {
		if name, ok := strings.CutPrefix(reference, section); ok && !strings.Contains(name, "/") {
			return unescape(name)
		}
	}
	return ""
}

// connectReferences finds cycles of references and combinators with Tarjan's algorithm. It returns
// the earliest index reached by a back edge. A cycle such as `type T = T | string` cannot be declared.
func (p *parser) connectReferences(ref *schemaReference) int {
	p.open = append(p.open, ref)
	index := len(p.open)
	ref.stackIndex = index

	low := math.MaxInt
	alias := transparentReferences(ref.target, func(name string) {
		next := p.resolve(name)
		switch {
		case next.err != nil:
			// The ordered parse reports errors, including whether it reaches this reference.
		case next.stackIndex != 0:
			low = min(low, next.stackIndex)
		case next.state == referenceUnchecked:
			low = min(low, p.connectReferences(next))
		}
	})
	if low >= index {
		state := referenceTarget
		switch {
		case low == index:
			state = referenceSelfDefined
		case alias:
			state = referenceAlias
		}
		for _, member := range p.open[index-1:] {
			member.state, member.stackIndex = state, 0
		}
		p.open = p.open[:index-1]
	}
	return low
}

// transparentReferences follows references through the first applicable combinator and reports
// whether the schema is an alias, a reference wrapped only by singleton combinators.
func transparentReferences(schema Value, visit func(string)) bool {
	object, _ := schema.(Object)
	if next, ok := object["$ref"].(string); ok {
		visit(next)
		return true
	}
	_, items := schemaCombinator(object)
	if len(items) == 1 {
		return transparentReferences(items[0], visit)
	}
	for _, item := range items {
		transparentReferences(item, visit)
	}
	return false
}

var combinators = []struct {
	key  string
	kind typeKind
}{{"anyOf", kindUnion}, {"oneOf", kindUnion}, {"allOf", kindIntersection}}

func schemaCombinator(object Object) (typeKind, []Value) {
	for _, combinator := range combinators {
		if items, ok := object[combinator.key].([]Value); ok {
			return combinator.kind, items
		}
	}
	return kindUnknown, nil
}

func (p *parser) extra(value Value, present bool, depth int) (extra, error) {
	if !present {
		return extra{kind: extraImplicit}, nil
	}
	if value == false {
		return extra{kind: extraClosed}, nil
	}
	before := p.mentions
	item, err := p.parse(value, depth+1)
	if err != nil {
		return extra{}, err
	}
	return extra{kind: extraOpen, value: &item, recursive: p.mentions > before}, nil
}

func (p *parser) parseAll(items []Value, depth int) ([]typ, error) {
	types := make([]typ, len(items))
	for i, item := range items {
		value, err := p.parse(item, depth+1)
		if err != nil {
			return nil, err
		}
		types[i] = value
	}
	return types, nil
}

func (p *parser) parse(schema Value, depth int) (typ, error) {
	if err := p.ctx.Err(); err != nil {
		return typ{}, err
	}
	p.deepest = max(p.deepest, depth)
	if depth > schemaDepthLimit {
		return typ{kind: kindUnknown}, nil
	}
	object, ok := schema.(Object)
	if !ok {
		switch schema {
		case false:
			return typ{kind: kindNever}, nil
		case true:
			return typ{kind: kindUnknown}, nil
		}
		return typ{}, errors.New("schema must be an object or boolean")
	}
	if _, marked := object["x-mcp-file"]; marked && p.files {
		return typ{kind: kindFile}, nil
	}
	if reference, ok := object["$ref"].(string); ok {
		return p.reference(reference, depth+1)
	}
	if kind, items := schemaCombinator(object); kind != kindUnknown {
		types, err := p.parseAll(items, depth)
		if err != nil {
			return typ{}, err
		}
		if len(types) == 1 && types[0].kind == kindDeclared {
			return types[0], nil
		}
		return typ{kind: kind, items: types}, nil
	}
	if value, ok := object["const"]; ok {
		return typ{kind: kindLiteral, literal: value}, nil
	}
	if values, ok := object["enum"].([]Value); ok {
		types := make([]typ, len(values))
		for i, value := range values {
			types[i] = typ{kind: kindLiteral, literal: value}
		}
		return typ{kind: kindUnion, items: types}, nil
	}
	if kinds, ok := object["type"].([]Value); ok {
		types := make([]typ, len(kinds))
		for i, kind := range kinds {
			variant := maps.Clone(object)
			variant["type"] = kind
			value, err := p.parse(variant, depth+1)
			if err != nil {
				return typ{}, err
			}
			types[i] = value
		}
		return typ{kind: kindUnion, items: types}, nil
	}
	kind, isString := object["type"].(string)
	switch kind {
	case "string":
		return typ{kind: kindString}, nil
	case "integer":
		return typ{kind: kindInteger}, nil
	case "number":
		return typ{kind: kindNumber}, nil
	case "boolean":
		return typ{kind: kindBoolean}, nil
	case "null":
		return typ{kind: kindNull}, nil
	case "array":
		prefix, ok := object["prefixItems"].([]Value)
		if _, declared := object["prefixItems"]; !declared {
			prefix, ok = object["items"].([]Value)
		}
		if ok {
			items, err := p.parseAll(prefix, depth)
			if err != nil {
				return typ{}, err
			}
			restKey := "additionalItems"
			if _, declared := object["prefixItems"]; declared {
				restKey = "items"
			}
			rest, declared := object[restKey]
			extra, err := p.extra(rest, declared, depth)
			if err != nil {
				return typ{}, err
			}
			count, _ := object["minItems"].(json.Number)
			min, _ := count.Int64()
			return typ{kind: kindTuple, items: items, min: int(max(min, 0)), extra: extra}, nil
		}
		items, declared := object["items"]
		if !declared {
			items = true
		}
		item, err := p.parse(items, depth+1)
		if err != nil {
			return typ{}, err
		}
		return typ{kind: kindArray, items: []typ{item}}, nil
	}
	_, hasProperties := object["properties"]
	if kind == "object" || !isString && hasProperties {
		properties, _ := object["properties"].(Object)
		fields := make([]field, 0, len(properties))
		for _, key := range sortedKeys(properties) {
			value, err := p.parse(properties[key], depth+1)
			if err != nil {
				return typ{}, err
			}
			fields = append(fields, field{name: key, value: value})
		}
		required, _ := object["required"].([]Value)
		for _, entry := range required {
			if name, ok := entry.(string); ok {
				if i, exists := slices.BinarySearchFunc(fields, field{name: name}, byName); exists {
					fields[i].required = true
				}
			}
		}
		additional, declared := object["additionalProperties"]
		extra, err := p.extra(additional, declared, depth)
		if err != nil {
			return typ{}, err
		}
		value := objectType(fields, extra)
		// A title names an object only if it names fields: tools title every property, and the type
		// of a free-form one is not worth a name.
		if title, ok := object["title"].(string); ok && len(fields) > 0 {
			value.definition = title
		}
		return value, nil
	}
	return typ{kind: kindUnknown}, nil
}

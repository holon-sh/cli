package mcptype

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// catalog is one binding's compiled tools.
type catalog map[string]compiledTool

type compiledTool struct {
	input, output shape
	structured    bool
}

func parseCatalog(ctx context.Context, entries map[string]contractTool, files bool, declares func(typ) bool) (catalog, error) {
	names := sortedKeys(entries)
	tools := make([]compiledTool, len(names))
	inputs, outputs := make([]*shape, len(names)), make([]*shape, len(names))
	for i, name := range names {
		tool := entries[name]
		input, err := parseShape(ctx, tool.Input, files)
		if err != nil {
			return catalog{}, err
		}
		output := shape{named: map[string]typ{}}
		if tool.Output != nil {
			if output, err = parseShape(ctx, tool.Output, false); err != nil {
				return catalog{}, err
			}
		}
		tools[i] = compiledTool{input: input, output: output, structured: tool.Output != nil}
		inputs[i], outputs[i] = &tools[i].input, &tools[i].output
	}
	// Inputs and outputs are named apart, so each shares only with its own kind.
	share(inputs, declares)
	share(outputs, declares)
	result := make(catalog, len(names))
	for i, name := range names {
		result[name] = tools[i]
	}
	return result, nil
}

// share declares each type that a definition or title names, each object that several places in
// shapes have in common and declares accepts, and each recursive type, once however many shapes
// mention it. Every other type stays where it is used.
func share(shapes []*shape, declares func(typ) bool) {
	s := &sharing{
		shapes: shapes, declares: declares, types: map[typeKey]*sharedType{},
		keys: map[*declaration]typeKey{}, labels: map[string]*sharedType{},
	}
	index := structureIndex{ids: map[string]int{}}
	for i, shape := range shapes {
		index.add(&shape.value)
		for _, ref := range shape.declared {
			index.add(&ref.value)
		}
		for name, value := range shape.named {
			index.add(&value)
			shape.named[name] = value
		}
		s.current = i
		s.count(shape.value, false)
		for _, name := range sortedKeys(shape.named) {
			s.count(shape.named[name], true)
		}
	}
	for _, shape := range shapes {
		recursive := shape.declared
		shape.declared = nil
		// Recursive types come first, in the order they were parsed.
		for _, ref := range recursive {
			s.attach(s.types[s.recursiveKey(ref)])
		}
		for _, ref := range recursive {
			s.reference(s.types[s.recursiveKey(ref)])
		}
		shape.value = s.rewrite(shape.value)
		named := make(map[string]typ, len(shape.named))
		for _, name := range sortedKeys(shape.named) {
			named[name] = s.rewrite(shape.named[name])
		}
		shape.named = named
	}
}

type sharing struct {
	shapes   []*shape
	declares func(typ) bool
	current  int // The shape being counted.
	types    map[typeKey]*sharedType
	keys     map[*declaration]typeKey
	labels   map[string]*sharedType // First attached declaration with each label.
}

// sharedType is a recursive or named type, or an object that might be shared.
type sharedType struct {
	declaration *declaration
	source      typ // The type as parsed, rewritten when first referenced.
	shape       int // The first shape that mentions it, which declares it.
	// Mentions, counting a type's contents once. A tool's definitions only repeat its own types
	// to index them, so they share a type only with other tools.
	uses, values int
	several      bool // Whether other shapes mention it.
	attached     bool
	built        bool
}

// declared reports whether the type is declared rather than written where it is used.
func (t *sharedType) declared() bool {
	return t.declaration.cyclic || t.declaration.definition != "" || t.values > 1 || t.uses > 1 && t.several
}

// candidate reports whether a type that is not recursive might be declared.
func candidate(value typ) bool {
	return value.definition != "" || value.kind == kindObject && len(value.fields) > 0
}

// count records the uses of value and the types it contains. A shape's named definitions are not
// values.
func (s *sharing) count(value typ, named bool) {
	if value.kind == kindDeclared {
		if !s.mention(s.recursiveKey(value.ref), value.ref.value, value.ref.definition, true, named) {
			return
		}
		value = value.ref.value
	} else if candidate(value) && !s.mention(keyOf(value), value, value.definition, false, named) {
		return
	}
	for _, item := range value.items {
		s.count(item, false)
	}
	for _, name := range sortedKeys(value.fields) {
		s.count(value.fields[name].value, false)
	}
	if value.extra.value != nil {
		s.count(*value.extra.value, false)
	}
}

// mention records a use of the type with key and reports whether it is the first.
func (s *sharing) mention(key typeKey, source typ, definition string, cyclic, named bool) bool {
	shared, seen := s.types[key]
	if !seen {
		label := definition
		if label == "" {
			label = structuralLabel(source)
		}
		shared = &sharedType{declaration: &declaration{cyclic: cyclic, definition: definition, label: label, key: key.spelling}, source: source, shape: s.current}
		s.types[key] = shared
	}
	shared.several = shared.several || shared.shape != s.current
	shared.uses++
	if !named {
		shared.values++
	}
	return !seen
}

// structuralLabel names an object that no definition or title names after its first three fields in
// key order, then Etc if it has more. A field is named by the definition or title that names its
// type, or else by its own name.
func structuralLabel(value typ) string {
	var label strings.Builder
	for i, name := range sortedKeys(value.fields) {
		if i == 3 {
			label.WriteString("Etc")
			break
		}
		member := value.fields[name].value
		switch {
		case member.kind == kindDeclared && member.ref.definition != "":
			name = member.ref.definition
		case member.definition != "":
			name = member.definition
		}
		label.WriteString(typeIdentifier(name))
	}
	return label.String()
}

// rewrite copies value, naming each shared type it contains.
func (s *sharing) rewrite(value typ) typ {
	if value.kind == kindDeclared {
		return s.reference(s.types[s.recursiveKey(value.ref)])
	}
	if candidate(value) {
		if shared := s.types[keyOf(value)]; shared.declared() && (value.definition != "" || s.declares(value)) {
			return s.reference(shared)
		}
	}
	return s.rewriteWithin(value)
}

func (s *sharing) rewriteWithin(value typ) typ {
	value.definition, value.structure = "", 0
	value.items = slices.Clone(value.items)
	for i, item := range value.items {
		value.items[i] = s.rewrite(item)
	}
	value.fields = maps.Clone(value.fields)
	for _, name := range sortedKeys(value.fields) {
		member := value.fields[name]
		value.fields[name] = field{value: s.rewrite(member.value), required: member.required}
	}
	if value.extra.value != nil {
		item := s.rewrite(*value.extra.value)
		value.extra.value = &item
	}
	return value
}

// attach adds a shared type to the declarations of the shape that first mentions it.
func (s *sharing) attach(shared *sharedType) {
	if !shared.attached {
		shared.attached = true
		shape := s.shapes[shared.shape]
		shape.declared = append(shape.declared, shared.declaration)
		// Only declarations with the same label need spelling to break the tie.
		label := shared.declaration.label
		if first := s.labels[label]; first != nil {
			for _, tied := range [2]*sharedType{first, shared} {
				if tied.declaration.key == "" {
					tied.declaration.key = spelling(tied.source)
				}
			}
		} else {
			s.labels[label] = shared
		}
	}
}

func (s *sharing) reference(shared *sharedType) typ {
	s.attach(shared)
	if !shared.built {
		shared.built = true
		shared.declaration.value = s.rewriteWithin(shared.source)
	}
	return typ{kind: kindDeclared, ref: shared.declaration}
}

func (s *sharing) recursiveKey(ref *declaration) typeKey {
	key, ok := s.keys[ref]
	if !ok {
		key = keyOf(typ{kind: kindDeclared, ref: ref})
		s.keys[ref] = key
	}
	return key
}

// typeKey compares acyclic types by their interned structure, and types that reach a recursive
// declaration by a spelling that accounts for declaration identity throughout the graph.
type typeKey struct {
	structure int
	spelling  string
}

func keyOf(value typ) typeKey {
	if value.structure != 0 {
		return typeKey{structure: value.structure}
	}
	return typeKey{spelling: spelling(value)}
}

type structureIndex struct {
	ids     map[string]int
	speller typeSpeller
}

// add interns a node using its local spelling and the IDs of its children. A zero ID means the
// type reaches a recursive declaration. Its identity depends on the whole graph at the point of use.
func (index *structureIndex) add(value *typ) {
	if value.kind == kindDeclared {
		return
	}
	acyclic := true
	for i := range value.items {
		item := &value.items[i]
		index.add(item)
		acyclic = acyclic && item.structure != 0
	}
	for name, member := range value.fields {
		index.add(&member.value)
		value.fields[name] = member
		acyclic = acyclic && member.value.structure != 0
	}
	if value.extra.value != nil {
		index.add(value.extra.value)
		acyclic = acyclic && value.extra.value.structure != 0
	}
	if !acyclic {
		return
	}
	index.speller.out = index.speller.out[:0]
	index.speller.write(*value)
	out := index.speller.out
	id, ok := index.ids[string(out)]
	if !ok {
		id = len(index.ids) + 1
		index.ids[string(out)] = id
	}
	value.structure = id
}

func spelling(value typ) string {
	speller := typeSpeller{seen: map[*declaration]int{}}
	speller.write(value)
	return string(speller.out)
}

type typeSpeller struct {
	out  []byte
	seen map[*declaration]int // When nil, spell children by interned ID.
}

func (s *typeSpeller) child(value typ) {
	if s.seen != nil {
		s.write(value)
		return
	}
	s.out = append(s.out, '(')
	s.out = strconv.AppendInt(s.out, int64(value.structure), 10)
	s.out = append(s.out, ')')
}

// write includes definition names and titles. A recursive declaration is spelled out on its first
// visit and numbered thereafter, preserving the identity of repeated references.
func (s *typeSpeller) write(value typ) {
	s.out = append(s.out, '(')
	s.out = strconv.AppendInt(s.out, int64(value.kind), 10)
	s.out = append(s.out, encode(value.definition)...)
	switch value.kind {
	case kindDeclared:
		if number, ok := s.seen[value.ref]; ok {
			s.out = append(s.out, '#')
			s.out = strconv.AppendInt(s.out, int64(number), 10)
			s.out = append(s.out, ')')
			return
		}
		s.seen[value.ref] = len(s.seen)
		s.out = append(s.out, encode(value.ref.definition)...)
		s.child(value.ref.value)
	case kindLiteral:
		s.out = append(s.out, encode(value.literal)...)
	case kindTuple:
		s.out = strconv.AppendInt(s.out, int64(value.min), 10)
	}
	for _, item := range value.items {
		s.child(item)
	}
	for _, name := range sortedKeys(value.fields) {
		member := value.fields[name]
		s.out = append(s.out, encode(name)...)
		s.out = strconv.AppendBool(s.out, member.required)
		s.child(member.value)
	}
	if value.kind == kindTuple || value.kind == kindObject {
		s.out = strconv.AppendInt(s.out, int64(value.extra.kind), 10)
		s.out = strconv.AppendBool(s.out, value.extra.recursive)
		if value.extra.value != nil {
			s.child(*value.extra.value)
		}
	}
	s.out = append(s.out, ')')
}

func compileCatalogs(ctx context.Context, request generateRequest, entries func(contract) map[string]contractTool, files bool) (map[string]catalog, error) {
	catalogs := make(map[string]catalog, len(request.contracts))
	for _, name := range sortedKeys(request.contracts) {
		compiled, err := parseCatalog(ctx, entries(request.contracts[name]), files, declaresShared[request.Target])
		if err != nil {
			return nil, err
		}
		catalogs[name] = compiled
	}
	return catalogs, nil
}

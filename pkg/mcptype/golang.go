package mcptype

import (
	"cmp"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var asciiWords = regexp.MustCompile(`[a-zA-Z0-9]+`)

// goTagName matches ASCII JSON struct-tag names; "-" alone means omission.
var goTagName = regexp.MustCompile(`^[a-zA-Z0-9` + regexp.QuoteMeta(" !#$%&()*+./:;<=>?@[]^_{|}~") + `-]+$`)

// typeIdentifier turns any name into a capitalized ASCII identifier.
func typeIdentifier(value string) string {
	words := asciiWords.FindAllString(value, -1)
	for i, word := range words {
		words[i] = strings.ToUpper(word[:1]) + word[1:]
	}
	name := strings.Join(words, "")
	if name != "" && name[0] >= '0' && name[0] <= '9' {
		name = "X" + name
	}
	return cmp.Or(name, "Value")
}

func unique(names map[string]bool, preferred string) string {
	name := preferred
	for suffix := 2; names[name]; suffix++ {
		name = fmt.Sprintf("%s%d", preferred, suffix)
	}
	names[name] = true
	return name
}

// goRecursive reports whether a recursive type keeps its recursion in Go, which arrays and objects
// do. The others are unions, intersections and tuples, which decode as raw JSON as usual.
func goRecursive(value typ) bool {
	return value.kind == kindArray || value.kind == kindObject
}

func goStruct(value typ) bool {
	if value.kind != kindObject || len(value.fields) == 0 || value.extra.kind == extraOpen {
		return false
	}
	for name := range value.fields {
		if name == "-" || !goTagName.MatchString(name) {
			return false
		}
	}
	return true
}

const goRawMessage = "json.RawMessage"

// goRawJSON reports whether a type decodes as raw JSON, by whatever name.
func goRawJSON(value typ) bool {
	for value.kind == kindDeclared && !value.ref.cyclic {
		value = value.ref.value
	}
	return goAtom(unwrapGo(value)) == goRawMessage
}

func unwrapGo(value typ) typ {
	for (value.kind == kindUnion || value.kind == kindIntersection) && len(value.items) == 1 {
		value = value.items[0]
	}
	return value
}

func goAtom(value typ) string {
	switch value.kind {
	case kindDeclared:
		if value.ref.cyclic && !goRecursive(value.ref.value) {
			return goRawMessage
		}
		return value.ref.name
	case kindString:
		return "string"
	case kindInteger, kindNumber:
		return "json.Number"
	case kindBoolean:
		return "bool"
	case kindLiteral:
		switch value.literal.(type) {
		case string:
			return "string"
		case bool:
			return "bool"
		case json.Number:
			return "json.Number"
		}
	case kindArray, kindObject:
		return ""
	}
	return goRawMessage
}

func writeGo(out *strings.Builder, value typ, pointer bool) {
	if pointer && value.kind == kindDeclared {
		pointer = !goRawJSON(value)
	}
	value = unwrapGo(value)
	atom := goAtom(value)
	if pointer && atom != goRawMessage {
		out.WriteByte('*')
	}
	switch {
	case value.kind == kindArray:
		out.WriteString("[]")
		writeGo(out, value.items[0], false)
	case value.kind != kindObject:
		out.WriteString(atom)
	case goStruct(value):
		writeGoStruct(out, value)
	case len(value.fields) == 0 && value.extra.kind == extraOpen:
		out.WriteString("map[string]")
		writeGo(out, *value.extra.value, false)
	default:
		out.WriteString("map[string]" + goRawMessage)
	}
}

func writeGoStruct(out *strings.Builder, value typ) {
	names := map[string]bool{}
	out.WriteString("struct {\n")
	for _, name := range sortedKeys(value.fields) {
		member := value.fields[name]
		tagName := name
		if !member.required {
			tagName += ",omitempty"
		}
		out.WriteByte('\t')
		out.WriteString(unique(names, typeIdentifier(name)))
		out.WriteByte(' ')
		// A struct cannot contain a recursive type by value, since that type may contain the struct.
		pointer := !member.required || member.value.kind == kindDeclared && member.value.ref.cyclic
		writeGo(out, member.value, pointer)
		out.WriteByte(' ')
		out.WriteString(quoted("json:" + quoted(tagName)))
		out.WriteByte('\n')
	}
	out.WriteByte('}')
}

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

// Arrays and objects have composite representations in Go and can keep their recursion.
func goComposite(value typ) bool {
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

// goRawJSON follows a field's aliases before checking how its type is spelled.
func goRawJSON(value typ) bool {
	for value.kind == kindDeclared && !value.ref.cyclic {
		value = value.ref.value
	}
	value = unwrapGo(value)
	return !goComposite(value) && goTypeName(value) == goRawMessage
}

func unwrapGo(value typ) typ {
	for (value.kind == kindUnion || value.kind == kindIntersection) && len(value.items) == 1 {
		value = value.items[0]
	}
	return value
}

func goTypeName(value typ) string {
	switch value.kind {
	case kindDeclared:
		if value.ref.cyclic && !goComposite(value.ref.value) {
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
	}
	return goRawMessage
}

func writeGo(out *strings.Builder, value typ) {
	value = unwrapGo(value)
	switch value.kind {
	case kindArray:
		out.WriteString("[]")
		writeGo(out, value.items[0])
	case kindObject:
		if goStruct(value) {
			writeGoStruct(out, value.fields)
			return
		}
		out.WriteString("map[string]")
		if len(value.fields) == 0 && value.extra.kind == extraOpen {
			writeGo(out, *value.extra.value)
		} else {
			out.WriteString(goRawMessage)
		}
	default:
		out.WriteString(goTypeName(value))
	}
}

func writeGoStruct(out *strings.Builder, fields map[string]field) {
	names := map[string]bool{}
	out.WriteString("struct {\n")
	for _, name := range sortedKeys(fields) {
		member := fields[name]
		tagName := name
		if !member.required {
			tagName += ",omitempty"
		}
		out.WriteByte('\t')
		out.WriteString(unique(names, typeIdentifier(name)))
		out.WriteByte(' ')
		// A struct cannot contain a recursive type by value, since that type may contain the struct.
		pointer := !member.required || member.value.kind == kindDeclared && member.value.ref.cyclic
		if pointer && !goRawJSON(member.value) {
			out.WriteByte('*')
		}
		writeGo(out, member.value)
		out.WriteByte(' ')
		out.WriteString(quoted("json:" + quoted(tagName)))
		out.WriteByte('\n')
	}
	out.WriteByte('}')
}

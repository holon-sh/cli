package mcptype

import (
	"fmt"
	"strings"
)

// writeTypeScript writes a type. A free-form object is an index signature of unknown, and so is an
// open object that names fields, which would otherwise have to fit the signature's type.
func writeTypeScript(out *strings.Builder, value typ) {
	switch value.kind {
	case kindDeclared:
		out.WriteString(value.ref.name)
	case kindNever:
		out.WriteString("never")
	case kindString:
		out.WriteString("string")
	case kindInteger, kindNumber:
		out.WriteString("number")
	case kindBoolean:
		out.WriteString("boolean")
	case kindFile:
		out.WriteString("Blob") // A browser's File is one, and so is what Node's fs.openAsBlob returns.
	case kindNull:
		out.WriteString("null")
	case kindLiteral:
		switch value.literal.(type) {
		case []Value, Object:
			out.WriteString("unknown")
		default:
			out.Write(encode(value.literal))
		}
	case kindArray:
		out.WriteString("Array<")
		writeTypeScript(out, value.items[0])
		out.WriteByte('>')
	case kindUnion:
		if len(value.items) == 0 {
			out.WriteString("never")
			return
		}
		writeTypeScriptList(out, value.items, " | ")
	case kindIntersection:
		if len(value.items) == 0 {
			out.WriteString("unknown")
			return
		}
		writeTypeScriptList(out, value.items, " & ")
	case kindTuple:
		out.WriteByte('[')
		for i, item := range value.items {
			if i > 0 {
				out.WriteString(", ")
			}
			writeTypeScript(out, item)
			if i >= value.min {
				out.WriteByte('?')
			}
		}
		if value.extra.kind != extraClosed && len(value.items) > 0 {
			out.WriteString(", ")
		}
		switch value.extra.kind {
		case extraImplicit:
			out.WriteString("...unknown[]")
		case extraOpen:
			if value.extra.recursive {
				// tsc rejects `type T = [A, ...Array<T>]` but accepts this spelling.
				out.WriteString("...")
				writeTypeScript(out, *value.extra.value)
				out.WriteString("[]")
			} else {
				out.WriteString("...Array<")
				writeTypeScript(out, *value.extra.value)
				out.WriteByte('>')
			}
		}
		out.WriteByte(']')
	case kindObject:
		out.WriteString("{ ")
		for i, member := range value.fields {
			if i > 0 {
				out.WriteByte(' ')
			}
			out.WriteString(quoted(member.name))
			if !member.required {
				out.WriteByte('?')
			}
			out.WriteString(": ")
			writeTypeScript(out, member.value)
			out.WriteByte(';')
		}
		if value.extra.kind != extraClosed {
			if len(value.fields) > 0 {
				out.WriteByte(' ')
			}
			out.WriteString("[key: string]: ")
			if value.extra.kind == extraOpen && len(value.fields) == 0 {
				writeTypeScript(out, *value.extra.value)
			} else {
				out.WriteString("unknown")
			}
			out.WriteByte(';')
		}
		out.WriteString(" }")
	default:
		out.WriteString("unknown")
	}
}

func writeTypeScriptList(out *strings.Builder, items []typ, separator string) {
	out.WriteByte('(')
	for i, item := range items {
		if i > 0 {
			out.WriteString(separator)
		}
		writeTypeScript(out, item)
	}
	out.WriteByte(')')
}

// generateTypeScript writes the declared types, then the interfaces of inputs, outputs, input
// definitions and output definitions under the names given, leaving out any named "". Declared types
// take identifiers that names does not hold yet, and names keeps them.
func generateTypeScript(contracts map[string]catalog, names nameAllocator, interfaces [4]string) string {
	var out strings.Builder
	exports := make([]strings.Builder, 4)
	for i, name := range interfaces {
		fmt.Fprintf(&exports[i], "export interface %s {\n", name)
	}
	for _, binding := range sortedKeys(contracts) {
		for i := range exports {
			fmt.Fprintf(&exports[i], "  %s: {\n", quoted(binding))
		}
		tools := contracts[binding]
		nameDeclarations(names, binding, tools)
		for _, name := range sortedKeys(tools) {
			tool := tools[name]
			for index, shape := range []shape{tool.input, tool.output} {
				if index == 1 && !tool.structured {
					continue
				}
				for _, ref := range shape.declared {
					fmt.Fprintf(&out, "export type %s = ", ref.name)
					writeTypeScript(&out, ref.value)
					out.WriteString(";\n")
				}
				fmt.Fprintf(&exports[index], "    %s: ", quoted(name))
				writeTypeScript(&exports[index], shape.value)
				exports[index].WriteString(";\n")
				named := &exports[index+2]
				fmt.Fprintf(named, "    %s: { ", quoted(name))
				for i, definition := range sortedKeys(shape.named) {
					if i > 0 {
						named.WriteByte(' ')
					}
					fmt.Fprintf(named, "%s: ", quoted(definition))
					writeTypeScript(named, shape.named[definition])
					named.WriteByte(';')
				}
				named.WriteString(" };\n")
			}
		}
		for i := range exports {
			exports[i].WriteString("  };\n")
		}
	}
	for i := range exports {
		if interfaces[i] != "" {
			out.WriteString(exports[i].String())
			out.WriteString("}\n")
		}
	}
	return out.String()
}

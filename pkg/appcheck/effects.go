package appcheck

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// function is a function of the checked app, or a tool of an app that it calls. A variable or a field is one too, which uses
// what the app assigns to it.
type function struct {
	ID    string
	Name  string
	Hints *hints // of a declared function or a tool
	Uses  []use

	// A type, such as a class, an interface or an object, has these too.
	Members  map[string]string // the IDs of its members and of those it inherits, by their names
	Bases    []string          // the types that it extends
	Requires []string          // for an interface: the names of the members that a type needs to fit it
}

// hints are the [ToolAnnotations] that say what a tool does. One with neither says nothing.
//
// [ToolAnnotations]: https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations
type hints struct{ ReadOnlyHint, DestructiveHint *bool }

// use is where a function names another, to call it or to hand it on. In a.b that is b, and Of is a, which counts where the
// app has no b of its own, such as for a method of a library. If a is no name but a call, that is a use for itself.
type use struct {
	ID, At string
	Of     []use
}

const (
	reads = iota
	adds
	destroys
)

// effect returns the most that a tool with the hints does. Without hints it returns the least, so that nothing is refused.
func (h *hints) effect() int {
	switch {
	case h == nil || h.ReadOnlyHint == nil && h.DestructiveHint == nil, h.ReadOnlyHint != nil && *h.ReadOnlyHint:
		return reads
	case h.DestructiveHint != nil && !*h.DestructiveHint:
		return adds
	}
	return destroys
}

// standIn makes the members of a type count for those of each type that it extends, and of each interface that it fits.
func standIn(functions []*function, byID map[string]*function) {
	types := slices.DeleteFunc(slices.Clone(functions), func(f *function) bool { return f.Members == nil })
	countsFor := map[string][]*function{}
	for _, other := range types {
		for _, t := range types {
			lacks := func(name string) bool { return t.Members[name] == "" }
			if !slices.Contains(t.Bases, other.ID) && (other.Requires == nil || slices.ContainsFunc(other.Requires, lacks)) {
				continue
			}
			for name, member := range other.Members {
				if own := t.Members[name]; own != "" && own != member {
					name, _, _ = strings.Cut(name, ";")
					countsFor[own] = append(countsFor[own], &function{ID: member, Name: name})
				}
			}
		}
	}
	// A member that is only described is known once one that counts for it is. That can be described itself.
	for known := slices.Clone(functions); len(known) > 0; known = known[1:] {
		for _, member := range countsFor[known[0].ID] {
			if byID[member.ID] == nil {
				byID[member.ID] = member
				known = append(known, member)
			}
			byID[member.ID].Uses = append(byID[member.ID].Uses, use{ID: known[0].ID})
		}
	}
}

// checkEffects refuses a declared function that names, itself or through the app's other functions, variables and fields, a
// function or tool that does more than it declares. This is the only place that has the rule: the SDKs run every call.
func checkEffects(functions []*function, stdout io.Writer) error {
	byID := map[string]*function{}
	for _, f := range functions {
		byID[f.ID] = f
	}
	standIn(functions, byID)
	var refused error
	for _, declared := range functions {
		if declared.Hints == nil {
			continue
		}
		allowed, seen := declared.Hints.effect(), map[string]bool{}
		var follow func(uses []use, at string, through []string)
		follow = func(uses []use, at string, through []string) {
			for _, use := range uses {
				at, named := cmp.Or(use.At, at), byID[use.ID]
				switch {
				case named == nil:
					follow(use.Of, at, through)
				case seen[named.ID]:
				case named.Hints != nil:
					if does := named.Hints.effect(); does > allowed && !seen[at] {
						seen[at] = true
						path := ""
						if len(through) > 0 {
							path = " (through " + strings.Join(through, ", ") + ")"
						}
						fmt.Fprintf(stdout, "%s: %s is declared %s and calls %s, which %s%s\n", at, declared.Name,
							[]string{"read", "non-destructive"}[allowed], named.Name, []string{adds: "is not read-only", destroys: "may be destructive"}[does], path)
						refused = errors.New("calls that do more than their function declares")
					}
				default:
					seen[named.ID] = true
					follow(named.Uses, at, slices.Compact(append(slices.Clip(through), named.Name)))
				}
			}
		}
		follow(declared.Uses, "", nil)
	}
	return refused
}

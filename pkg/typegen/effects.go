package typegen

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// function is a function of the checked app, one of its types, or a tool of an app that it calls, whose uses are not known.
type function struct {
	ID    string
	Name  string
	Hints *hints // of a declared function or a tool
	Uses  []use
	Holds []hold

	Abstract bool              // for an interface: every type with members of the same names stands for it
	Bases    []string          // the types that a type extends
	Members  map[string]string // the IDs of a type's own members, by name
	Optional []string          // the names of the members that a type fits an interface without
}

// hints are the [ToolAnnotations] that say what a tool does. One with neither says nothing.
//
// [ToolAnnotations]: https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations
type hints struct{ ReadOnlyHint, DestructiveHint *bool }

// use is where a function names another, to call it or to hand it on.
type use struct{ ID, At string }

// hold is where a function keeps what it names in a variable, a parameter or a field, whose ID is In.
type hold struct {
	In string
	use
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

// graph follows the functions of an app by name.
type graph struct {
	functions map[string]*function
	held      map[string][]use // what may be in a variable, a parameter or a field
	seen      map[string]bool
}

// follow calls found for each declared function and tool that uses lead to. A use without a place has the one before it.
func (g *graph) follow(uses []use, at string, through []string, found func(called *function, at string, through []string)) {
	for _, use := range uses {
		called, at := g.functions[use.ID], cmp.Or(use.At, at)
		if called != nil && called.Hints != nil {
			found(called, at, through)
			continue
		}
		if g.seen[use.ID] {
			continue
		}
		g.seen[use.ID] = true
		through := through
		if called != nil {
			if len(through) == 0 || through[len(through)-1] != called.Name {
				through = append(slices.Clip(through), called.Name)
			}
			g.run(called, at, through, found)
		}
		g.follow(g.held[use.ID], at, through, found)
	}
}

func (g *graph) run(f *function, at string, through []string, found func(*function, string, []string)) {
	for _, hold := range f.Holds {
		g.held[hold.In] = append(slices.Clip(g.held[hold.In]), hold.use)
		if g.seen[hold.In] {
			g.follow([]use{hold.use}, at, through, found)
		}
	}
	g.follow(f.Uses, at, through, found)
}

// standIn makes the members of a type stand for those of each interface that it fits, and of each type that it extends.
func standIn(functions []*function) {
	types := map[string]*function{}
	for _, f := range functions {
		if f.Members != nil {
			types[f.ID] = f
		}
	}
	var members func(t *function) map[string]string
	members = func(t *function) map[string]string {
		all := map[string]string{}
		for _, base := range t.Bases {
			if base := types[base]; base != nil {
				maps.Copy(all, members(base))
				t.Bases = append(t.Bases, base.Bases...)
			}
		}
		maps.Copy(all, t.Members)
		t.Members, t.Bases = all, slices.Compact(slices.Sorted(slices.Values(t.Bases)))
		return all
	}
	for _, t := range types {
		members(t)
	}
	for _, t := range types {
		for _, other := range types {
			fits := other.Abstract
			for name := range other.Members {
				fits = fits && (t.Members[name] != "" || slices.Contains(other.Optional, name))
			}
			for name, member := range other.Members {
				if own := t.Members[name]; (fits || slices.Contains(t.Bases, other.ID)) && own != "" && own != member {
					t.Holds = append(t.Holds, hold{member, use{ID: own}})
				}
			}
		}
	}
}

// checkEffects refuses a declared function that can reach a function or tool that does more than it declares. It follows
// the app's own functions by name, and what the app stores as it starts. This is the only place that has the rule: the SDKs
// run every call.
func checkEffects(functions []*function, stdout io.Writer) error {
	byID := map[string]*function{}
	for _, f := range functions {
		byID[f.ID] = f
	}
	reach := func(held map[string][]use) *graph { return &graph{byID, maps.Clone(held), map[string]bool{}} }
	ignore := func(*function, string, []string) {}
	standIn(functions)

	// What no declared function reaches runs as the app starts, or on its own.
	reached, starting := reach(map[string][]use{}), reach(map[string][]use{})
	for _, f := range functions {
		if f.Hints != nil {
			reached.run(f, "", nil, ignore)
		}
	}
	for _, f := range functions {
		if f.Hints == nil && !reached.seen[f.ID] {
			starting.follow([]use{{ID: f.ID}}, "", nil, ignore)
		}
	}

	var refused error
	for _, declared := range functions {
		if declared.Hints == nil {
			continue
		}
		allowed, told := declared.Hints.effect(), map[string]bool{}
		reach(starting.held).run(declared, "", nil, func(called *function, at string, through []string) {
			if called.Hints.effect() <= allowed || told[at] {
				return
			}
			told[at] = true
			path := ""
			if len(through) > 0 {
				path = " (through " + strings.Join(through, ", ") + ")"
			}
			fmt.Fprintf(stdout, "%s: %s is declared %s and calls %s, which %s%s\n", at, declared.Name,
				[]string{"read", "non-destructive"}[allowed], called.Name, []string{adds: "is not read-only", destroys: "may be destructive"}[called.Hints.effect()], path)
			refused = errors.New("calls that do more than their function declares")
		})
	}
	return refused
}

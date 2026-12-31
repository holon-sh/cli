package typegen

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// function is a function of the checked app, or a tool of an app that it calls, whose uses are not known.
type function struct {
	ID    string
	Name  string
	Hints *hints // of a declared function or a tool
	Uses  []use
}

// hints are the [ToolAnnotations] that say what a tool does. One with neither says nothing.
//
// [ToolAnnotations]: https://modelcontextprotocol.io/specification/2026-07-28/schema#toolannotations
type hints struct{ ReadOnlyHint, DestructiveHint *bool }

// use is where a function names another, to call it or to hand it on.
type use struct{ ID, At string }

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

// checkEffects refuses a declared function that can reach a function or tool that does more than it declares. It follows
// the app's own functions by name. It does not see what is called through an interface or by a tool's name in a string.
// This is the only place that has the rule: the SDKs run every call.
func checkEffects(functions []*function, stdout io.Writer) error {
	byID := map[string]*function{}
	for _, f := range functions {
		byID[f.ID] = f
	}
	var refused error
	for _, declared := range functions {
		if declared.Hints == nil {
			continue
		}
		allowed, seen := declared.Hints.effect(), map[string]bool{}
		var follow func(f *function, through []string)
		follow = func(f *function, through []string) {
			for _, use := range f.Uses {
				called := byID[use.ID]
				switch {
				case called == nil:
				case called.Hints == nil && !seen[called.ID]:
					seen[called.ID] = true
					follow(called, append(slices.Clip(through), called.Name))
				case called.Hints.effect() > allowed && !seen[use.At]:
					seen[use.At] = true
					path := ""
					if len(through) > 0 {
						path = " (through " + strings.Join(through, ", ") + ")"
					}
					fmt.Fprintf(stdout, "%s: %s is declared %s and calls %s, which %s%s\n", use.At, declared.Name,
						[]string{"read", "non-destructive"}[allowed], called.Name, []string{adds: "is not read-only", destroys: "may be destructive"}[called.Hints.effect()], path)
					refused = errors.New("calls that do more than their function declares")
				}
			}
		}
		follow(declared, nil)
	}
	return refused
}

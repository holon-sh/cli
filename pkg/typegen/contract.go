package typegen

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/holon-sh/cli/internal/flong"
)

type Identity struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

func (i Identity) String() string { return i.Name + "@" + i.Version }

type Tool struct {
	Name   string          `json:"name"`
	Input  json.RawMessage `json:"inputSchema"`
	Output json.RawMessage `json:"outputSchema,omitempty"`
}

func byName(a, b Tool) int { return cmp.Compare(a.Name, b.Name) }

type Resource struct {
	URI    string          `json:"uri"`
	Output json.RawMessage `json:"outputSchema"`
}

type Event struct {
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"inputSchema"`
	Payload json.RawMessage `json:"payloadSchema"`
}

type Contract struct {
	Tools     []Tool     `json:"tools"`
	Resources []Resource `json:"resources,omitempty"`
	Events    []Event    `json:"events,omitempty"`
}

type kind struct{ name, input, output string }

const (
	toolKind = iota
	resourceKind
	eventKind
)

var kinds = [...]kind{
	toolKind:     {"tool", "input", "output"},
	resourceKind: {"resource", "", "contents"},
	eventKind:    {"event", "arguments", "data"},
}

func (c *Contract) lists() [len(kinds)][]Tool {
	lists := [len(kinds)][]Tool{toolKind: c.Tools}
	for _, resource := range c.Resources {
		lists[resourceKind] = append(lists[resourceKind], Tool{Name: resource.URI, Input: json.RawMessage(`{"type":"object"}`), Output: resource.Output})
	}
	for _, event := range c.Events {
		lists[eventKind] = append(lists[eventKind], Tool{Name: event.Name, Input: event.Input, Output: event.Payload})
	}
	return lists
}

func listed(tools []Tool) []json.RawMessage {
	list := make([]json.RawMessage, len(tools))
	for i, tool := range tools {
		list[i], _ = json.Marshal(tool)
	}
	return list
}

func (c *Contract) check() error {
	lists := c.lists()
	for i, tools := range lists {
		names := map[string]bool{}
		for _, tool := range tools {
			if names[tool.Name] {
				return fmt.Errorf("%s %s is listed twice", kinds[i].name, tool.Name)
			}
			names[tool.Name] = true
			if i != toolKind && tool.Output == nil {
				return fmt.Errorf("%s %s has no %s schema", kinds[i].name, tool.Name, kinds[i].output)
			}
		}
	}
	_, err := flong.Check(listed(slices.Concat(lists[:]...)))
	return err
}

package typegen

import (
	"maps"
	"regexp"
	"slices"

	flong "github.com/holon-sh/flong/go"
)

var goPackage = regexp.MustCompile(`(?m)^package (\w+)$`)

func goSlot(contracts map[string]*Contract) (map[string][]byte, error) {
	slot := newSlotFiles(TargetGo)
	for _, alias := range slices.Sorted(maps.Keys(contracts)) {
		list := "the tools of alias " + alias
		generated, err := generate(flong.TargetGo, alias, list, contracts[alias].Tools)
		if err != nil {
			return nil, err
		}
		directory, err := declared(goPackage, generated["client.go"], list)
		if err != nil {
			return nil, err
		}
		if err := slot.place(directory, list, generated); err != nil {
			return nil, err
		}
	}
	return slot.files, nil
}

package mcptype

import "strconv"

// nameAllocator tracks one namespace. For each preferred name that has collided,
// every suffix from 2 through nextSuffix-1 is already in use.
type nameAllocator struct {
	used       map[string]bool
	nextSuffix map[string]int
}

func newNameAllocator(reserved ...string) *nameAllocator {
	names := &nameAllocator{used: map[string]bool{}}
	for _, name := range reserved {
		names.used[name] = true
	}
	return names
}

func (names *nameAllocator) unique(preferred string) string {
	name := preferred
	if names.used[name] {
		suffix := max(2, names.nextSuffix[preferred])
		for {
			name = preferred + strconv.Itoa(suffix)
			suffix++
			if !names.used[name] {
				break
			}
		}
		if names.nextSuffix == nil {
			names.nextSuffix = map[string]int{}
		}
		names.nextSuffix[preferred] = suffix
	}
	names.used[name] = true
	return name
}

func (names *nameAllocator) release(name string) {
	delete(names.used, name)
	if names.nextSuffix == nil {
		return
	}
	// Each split within the trailing digits can reopen a suffix for a different
	// preferred name. For example, Item22 can be Item+22 or Item2+2.
	firstSplit := max(0, len(name)-19) // A decimal int has at most 19 digits.
	for i := len(name) - 1; i >= firstSplit && name[i] >= '0' && name[i] <= '9'; i-- {
		preferred := name[:i]
		next, ok := names.nextSuffix[preferred]
		if !ok || name[i] == '0' {
			continue
		}
		if suffix, err := strconv.Atoi(name[i:]); err == nil && suffix >= 2 && suffix < next {
			names.nextSuffix[preferred] = suffix
		}
	}
}

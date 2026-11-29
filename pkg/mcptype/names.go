package mcptype

import "strconv"

// nameAllocator stores the next suffix to check for each occupied name.
// Every suffix from 2 through the stored suffix minus one is already in use.
type nameAllocator map[string]int

func newNameAllocator(reserved ...string) nameAllocator {
	names := make(nameAllocator, len(reserved))
	for _, name := range reserved {
		names[name] = 2
	}
	return names
}

func (names nameAllocator) unique(preferred string) string {
	name := preferred
	if suffix := names[preferred]; suffix != 0 {
		for {
			name = preferred + strconv.Itoa(suffix)
			suffix++
			if names[name] == 0 {
				break
			}
		}
		names[preferred] = suffix
	}
	names[name] = 2
	return name
}

func (names nameAllocator) release(name string) {
	delete(names, name)
	// Each split within the trailing digits can reopen a suffix for a different
	// preferred name. For example, Item22 can be Item+22 or Item2+2.
	firstSplit := max(0, len(name)-19) // A decimal int has at most 19 digits.
	for i := len(name) - 1; i >= firstSplit && name[i] >= '0' && name[i] <= '9'; i-- {
		if name[i] == '0' {
			continue
		}
		preferred := name[:i]
		if suffix, err := strconv.Atoi(name[i:]); err == nil && suffix >= 2 && suffix < names[preferred] {
			names[preferred] = suffix
		}
	}
}

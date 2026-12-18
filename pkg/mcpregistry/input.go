package mcpregistry

import (
	"fmt"
	"reflect"

	"github.com/holon-sh/protocol"
)

func validEnvironmentName(name string) error {
	if !protocol.ValidEnvName(name) {
		return fmt.Errorf("invalid environment name %q", name)
	}
	return nil
}

func mergeInput(env map[string]protocol.Input, name string, input protocol.Input) error {
	if err := validEnvironmentName(name); err != nil {
		return err
	}
	if err := input.Validate(); err != nil {
		return err
	}
	if prior, exists := env[name]; exists {
		required := prior.IsRequired || input.IsRequired
		prior.IsRequired, input.IsRequired = false, false
		if !reflect.DeepEqual(prior, input) {
			return fmt.Errorf("input %s conflicts with environment input", name)
		}
		input.IsRequired = required
	}
	env[name] = input
	return nil
}

// MergeInputs adds inputs to env, failing on a conflicting redeclaration.
func MergeInputs(env, inputs map[string]protocol.Input) error {
	for name, input := range inputs {
		if err := mergeInput(env, name, input); err != nil {
			return err
		}
	}
	return nil
}

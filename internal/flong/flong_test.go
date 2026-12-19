package flong

import "testing"

func TestNoToolsAreAnEmptyList(t *testing.T) {
	if _, err := Check(nil); err != nil {
		t.Error(err)
	}
	if _, err := Generate(GenerateRequest{Target: TargetGo, Name: "a"}); err != nil {
		t.Error(err)
	}
}

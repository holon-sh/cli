package appartifact_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/protocol"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content/memory"
)

func TestPublishValidatesTheRecord(t *testing.T) {
	const url = "https://api.example.com"
	model := "holon/upload/pokeapi@sha256:" + strings.Repeat("0123456789abcdef", 4)
	var tooMany []string
	for i := range 65 {
		tooMany = append(tooMany, fmt.Sprint("p", i))
	}
	for _, tc := range []struct {
		name    string
		runtime protocol.BuildRuntime
		valid   bool
	}{
		{"binding that uses a binding", protocol.BuildRuntime{Port: 8080, Binding: true, Bindings: []string{"store"}}, true},
		{"invalid binding name", protocol.BuildRuntime{Port: 8080, Bindings: []string{"BAD"}}, false},
		{"duplicate binding", protocol.BuildRuntime{Port: 8080, Bindings: []string{"store", "store"}}, false},
		{"self binding", protocol.BuildRuntime{Port: 8080, Bindings: []string{"app"}}, false},
		{"more than 64 bindings", protocol.BuildRuntime{Port: 8080, Bindings: tooMany}, false},
		{"remote binding", protocol.BuildRuntime{Binding: true, Remote: &protocol.Remote{URL: url}}, false},
		{"OpenAPI remote", protocol.BuildRuntime{Remote: &protocol.Remote{URL: url, OpenAPI: model}}, true},
		{"remote with a port", protocol.BuildRuntime{Port: 3000, Remote: &protocol.Remote{URL: url}}, false},
		{"OpenAPI model without a digest", protocol.BuildRuntime{Remote: &protocol.Remote{URL: url, OpenAPI: "holon/upload/pokeapi"}}, false},
		{"OpenAPI remote with headers", protocol.BuildRuntime{Remote: &protocol.Remote{URL: url, OpenAPI: model, Headers: map[string]string{"x-api-key": "key"}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := protocol.BuildRecord{SchemaVersion: 1, AppName: "app", Runtime: tc.runtime}
			_, err := appartifact.Publish(t.Context(), memory.New(), ocispec.DescriptorEmptyJSON, record, protocol.DevHost)
			if (err == nil) != tc.valid {
				t.Errorf("Publish() = %v, want valid=%t", err, tc.valid)
			}
		})
	}
}

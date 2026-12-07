package installation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

func TestRegistryDeploymentSelection(t *testing.T) {
	oci := json.RawMessage(`{"registryType":"oci","identifier":"ghcr.io/acme/example:1.0.0","transport":{"type":"stdio"}}`)
	httpOCI := json.RawMessage(`{"registryType":"oci","identifier":"ghcr.io/acme/example:1.0.0",
"transport":{"type":"streamable-http","url":"http://127.0.0.1:8082/mcp"}}`)
	invalidHTTP := json.RawMessage(`{"registryType":"oci","identifier":"ghcr.io/acme/example:1.0.0",
"transport":{"type":"streamable-http","url":"http://localhost:8082/mcp?tenant=west"}}`)
	remote := mcpregistry.Transport{Type: "streamable-http", URL: "https://mcp.example/mcp"}
	type deployment struct {
		image, remote string
		port          int32
	}
	stdio := &deployment{image: "ghcr.io/acme/example:1.0.0", port: 3000}
	for _, test := range []struct {
		name     string
		packages []json.RawMessage
		remotes  []mcpregistry.Transport
		want     *deployment
		rejected string
	}{
		{name: "package beside a remote", packages: []json.RawMessage{oci}, remotes: []mcpregistry.Transport{remote}, want: stdio},
		{name: "infer HTTP OCI", packages: []json.RawMessage{httpOCI}, want: &deployment{image: "ghcr.io/acme/example:1.0.0", port: 8082}},
		{name: "HTTP endpoint Holon cannot reach", packages: []json.RawMessage{invalidHTTP}, rejected: "transport.url must be"},
		{name: "invalid HTTP package is still a candidate", packages: []json.RawMessage{invalidHTTP, oci}, rejected: "ambiguous"},
		{name: "remotes only", remotes: []mcpregistry.Transport{remote}, rejected: remote.URL},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := descriptorDocument("example")
			document["packages"], document["remotes"] = test.packages, test.remotes
			source := descriptorRegistry(t, document)
			manifest, err := resolveManifestGraph(t.Context(), manifestSpec{access: &protocol.AppAccess{Server: &protocol.AccessRule{}}, Apps: []manifestApp{{Name: "example", registry: &source}}})
			if test.want == nil {
				if err == nil || !strings.Contains(err.Error(), test.rejected) {
					t.Fatalf("want %q, got %v", test.rejected, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			app := manifest.Apps[0].resolved
			got := deployment{image: app.Image, port: app.Port}
			if app.Remote != nil {
				got.remote = app.Remote.URL
			}
			if got != *test.want {
				t.Fatalf("deployment = %+v, want %+v", got, *test.want)
			}
		})
	}
}

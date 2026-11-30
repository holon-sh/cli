package installation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

func descriptorDocument(name string) map[string]any {
	return map[string]any{
		"$schema": "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json",
		"name":    "io.github.acme/" + name, "version": "1.4.2", "description": "Example MCP server",
		"packages": []any{map[string]any{
			"registryType": "oci", "identifier": "ghcr.io/acme/" + name + "@sha256:" + strings.Repeat("a", 64),
			"transport": map[string]any{"type": "streamable-http", "url": "http://localhost:3000/mcp"},
		}},
	}
}

func descriptorRegistry(t *testing.T, document map[string]any) *protocol.RegistrySource {
	t.Helper()
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"server": document})
	}))
	t.Cleanup(catalog.Close)
	return &protocol.RegistrySource{RegistryRef: protocol.RegistryRef{
		Name: document["name"].(string), Version: document["version"].(string), Registry: catalog.URL,
	}}
}

func writeDescriptor(t *testing.T, path string, document map[string]any) {
	t.Helper()
	data, _ := json.Marshal(document)
	testfiles.Write(t, filepath.Dir(path), map[string]string{filepath.Base(path): string(data)})
}

func TestDescriptorInstallAndSourceReplacement(t *testing.T) {
	beta := descriptorDocument("beta")
	beta["packages"].([]any)[0].(map[string]any)["transport"].(map[string]any)["url"] = "http://localhost:8080/mcp"
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"server": beta})
	}))
	defer catalog.Close()
	root := t.TempDir()
	t.Chdir(root)
	ref := protocol.RegistryRef{Name: "io.github.acme/beta", Version: "1.4.2", Registry: catalog.URL}
	alpha := descriptorDocument("alpha")
	delete(alpha, "packages")
	alpha["remotes"] = []any{map[string]any{"type": "streamable-http", "url": "https://mcp.example/mcp"}}
	alpha["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{
		"sh.holon": map[string]any{"requires": map[string]protocol.RegistryRef{"beta": ref}},
	}}
	writeDescriptor(t, filepath.Join(root, "alpha/server.json"), alpha)
	policy := &protocol.AppAccess{Server: &protocol.AccessRule{}}
	manifest := manifestSpec{Apps: []manifestApp{
		{Name: "alpha", Path: filepath.Join(root, "alpha"), Access: policy},
		{Name: "beta", Registry: &protocol.RegistrySource{RegistryRef: ref}, Access: policy},
	}}
	if _, err := resolveManifestGraph(t.Context(), manifest); err != nil {
		t.Fatal(err)
	}
	catalog.Close()
	delete(beta["packages"].([]any)[0].(map[string]any), "identifier")
	beta["remotes"] = []any{map[string]any{"type": "streamable-http", "url": "https://mcp.example/mcp"}}
	writeDescriptor(t, filepath.Join(root, "beta/server.json"), beta)
	manifest.Apps[1] = manifestApp{Name: "beta", Path: filepath.Join(root, "beta"), Access: policy}
	if _, err := resolveManifestGraph(t.Context(), manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Apps[1] = manifestApp{Name: "beta", Remote: &manifestRemote{URL: "https://beta.example/mcp"}, Access: policy}
	if _, err := resolveManifestGraph(t.Context(), manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Apps[1] = manifestApp{Name: "beta", Path: filepath.Join(root, "beta"), Access: policy}
	cycleBeta := descriptorDocument("beta")
	cycleBeta["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{
		"sh.holon": map[string]any{"requires": map[string]protocol.RegistryRef{
			"alpha": {Name: "io.github.acme/alpha", Version: "1.4.2"},
		}},
	}}
	writeDescriptor(t, filepath.Join(root, "beta-cycle/server.json"), cycleBeta)
	endpointAlpha := descriptorDocument("alpha")
	endpointAlpha["_meta"] = alpha["_meta"]
	endpointAlpha["packages"].([]any)[0].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "BETA_MCP_URL"}}
	writeDescriptor(t, filepath.Join(root, "alpha-endpoint/server.json"), endpointAlpha)
	for dir, metadata := range map[string]any{"invalid-metadata": map[string]any{"egress": json.RawMessage("null")}, "unknown-reach": map[string]any{"reach": "everyone"}} {
		invalidMetadata := descriptorDocument("invalid")
		invalidMetadata["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": metadata}}
		writeDescriptor(t, filepath.Join(root, dir, "server.json"), invalidMetadata)
	}
	for _, test := range []struct {
		name, want string
		change     func(*manifestSpec)
	}{
		{name: "missing directory", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "missing"), Access: policy}}
		}},
		{name: "file source", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "beta/server.json"), Access: policy}}
		}},
		{name: "invalid publisher metadata", want: "example descriptor: sh.holon metadata", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "invalid-metadata"), Access: policy}}
		}},
		{name: "unknown reach", want: "example descriptor: sh.holon metadata", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "unknown-reach"), Access: policy}}
		}},
		{name: "dependency directory without access", want: "app beta needs an access rule", change: func(p *manifestSpec) { p.Apps = p.Apps[:1] }},
		{name: "dependency cycle", want: "cycle", change: func(p *manifestSpec) {
			p.Apps[1].Path = filepath.Join(root, "beta-cycle")
		}},
		{name: "declared dependency endpoint", want: `invalid environment name "BETA_MCP_URL"`, change: func(p *manifestSpec) {
			p.Apps[0].Path = filepath.Join(root, "alpha-endpoint")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := manifest
			invalid.Apps = append([]manifestApp(nil), manifest.Apps...)
			test.change(&invalid)
			if _, err := resolveManifestGraph(t.Context(), invalid); err == nil || test.want != "" && !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestRequirementSource(t *testing.T) {
	for _, test := range []struct {
		name       string
		production map[string]protocol.App
		want       map[string][]string
	}{
		{name: "the source a requirement names is added", want: map[string][]string{"alpha": nil, "beta": {"zeta"}, "zeta": nil}},
		{name: "an app production runs is left as it is", production: map[string]protocol.App{"zeta": {Name: "zeta"}}, want: map[string][]string{"alpha": nil, "beta": {"zeta"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for name, requirement := range map[string]any{"alpha": map[string]string{"url": "https://zeta.example/mcp"}, "beta": map[string]bool{"mayAct": true}} {
				document := descriptorDocument(name)
				document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{
					"sh.holon": map[string]any{"requires": map[string]any{"zeta": requirement}},
				}}
				writeDescriptor(t, filepath.Join(root, name, "server.json"), document)
			}
			resolved, err := resolveManifestGraph(t.Context(), manifestSpec{
				access: &protocol.AppAccess{Server: &protocol.AccessRule{}}, deployed: test.production,
				Apps: []manifestApp{{Name: "beta", Path: filepath.Join(root, "beta")}, {Name: "alpha", Path: filepath.Join(root, "alpha")}},
			})
			if err != nil {
				t.Fatal(err)
			}
			mayAct := map[string][]string{}
			for _, app := range resolved.Apps {
				mayAct[app.Name] = app.resolved.MayAct
			}
			if diff := cmp.Diff(test.want, mayAct); diff != "" {
				t.Fatalf("resolved apps and who may act for them (-want +got):\n%s", diff)
			}
		})
	}
}

func TestDescriptorMetadata(t *testing.T) {
	appEgress := []any{map[string]any{"host": "API.Example.com.", "ports": []int{8443, 443, 443}}}
	for _, test := range []struct {
		name     string
		metadata map[string]any
		want     protocol.App
	}{
		{name: "app declaration", metadata: map[string]any{"egress": appEgress}, want: protocol.App{Egress: protocol.Egress{{Host: "api.example.com", Ports: []int32{443, 8443}}}}},
		{name: "app deny all", metadata: map[string]any{"egress": []any{}}, want: protocol.App{Egress: protocol.Egress{}}},
		{name: "person reach", metadata: map[string]any{"reach": "person"}, want: protocol.App{Reach: protocol.ReachPerson}},
		{name: "no declaration"},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := descriptorDocument("alpha")
			if test.metadata != nil {
				document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": test.metadata}}
			}
			path := filepath.Join(t.TempDir(), "server.json")
			writeDescriptor(t, path, document)
			testfiles.Write(t, filepath.Dir(path), map[string]string{manifestFileName: "apps:\n- name: alpha\n  path: .\n  access: {server: {}}\n"})
			parsed, err := resolveManifestFile(filepath.Join(filepath.Dir(path), manifestFileName))
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := resolveManifestGraph(t.Context(), parsed)
			if err != nil {
				t.Fatal(err)
			}
			got := resolved.Apps[0].resolved
			if diff := cmp.Diff(test.want, protocol.App{Egress: got.Egress, Reach: got.Reach}); diff != "" {
				t.Fatalf("effective metadata (-want +got):\n%s", diff)
			}
		})
	}
}

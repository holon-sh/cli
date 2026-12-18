package installation

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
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

func descriptorRegistry(t *testing.T, document map[string]any) protocol.RegistryRef {
	t.Helper()
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"server": document})
	}))
	t.Cleanup(catalog.Close)
	return protocol.RegistryRef{Name: document["name"].(string), Version: document["version"].(string), Registry: catalog.URL}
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
		{Name: "beta", registry: &ref, Access: policy},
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
	manifest.Apps[1] = manifestApp{Name: "beta", remote: "https://beta.example/mcp", Access: policy}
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
	unknownReach := descriptorDocument("invalid")
	unknownReach["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"reach": "everyone"}}}
	writeDescriptor(t, filepath.Join(root, "unknown-reach", "server.json"), unknownReach)
	for _, test := range []struct {
		name, want string
		change     func(*manifestSpec)
	}{
		{name: "missing directory", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "missing"), Access: policy}}
		}},
		{name: "file source", want: "example path must be a directory", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "beta/server.json"), Access: policy}}
		}},
		{name: "unknown reach", want: "example descriptor: sh.holon metadata", change: func(p *manifestSpec) {
			p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "unknown-reach"), Access: policy}}
		}},
		{name: "dependency directory without access", want: "app beta needs an access rule", change: func(p *manifestSpec) { p.Apps = p.Apps[:1] }},
		{name: "dependency cycle", want: "cycle", change: func(p *manifestSpec) {
			p.Apps[1].Path = filepath.Join(root, "beta-cycle")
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

func TestRequirementsNeverAddApps(t *testing.T) {
	root := t.TempDir()
	for name, requirement := range map[string]any{"alpha": map[string]string{"url": "https://zeta.example/mcp"}, "beta": map[string]bool{"mayAct": true}} {
		document := descriptorDocument(name)
		document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{
			"sh.holon": map[string]any{"requires": map[string]any{"zeta": requirement}},
		}}
		writeDescriptor(t, filepath.Join(root, name, "server.json"), document)
	}
	resolved, err := resolveManifestGraph(t.Context(), manifestSpec{
		access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		Apps:   []manifestApp{{Name: "beta", Path: filepath.Join(root, "beta")}, {Name: "alpha", Path: filepath.Join(root, "alpha")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mayAct := map[string][]string{}
	for _, app := range resolved.Apps {
		mayAct[app.Name] = app.resolved.MayAct
	}
	if diff := cmp.Diff(map[string][]string{"alpha": nil, "beta": {"zeta"}}, mayAct); diff != "" {
		t.Fatalf("resolved apps and who may act for them (-want +got):\n%s", diff)
	}
	if installed := resolved.installed(); !slices.Equal(installed, []string{"zeta"}) {
		t.Fatalf("apps left to the installation = %v", installed)
	}
}

func TestDescriptorMetadata(t *testing.T) {
	image := "ghcr.io/acme/own@sha256:" + strings.Repeat("b", 64)
	for _, test := range []struct {
		name     string
		metadata map[string]any
		want     protocol.App
	}{
		{name: "app deny all", metadata: map[string]any{"egress": []any{}}, want: protocol.App{Egress: protocol.Egress{}}},
		{name: "person reach", metadata: map[string]any{"reach": "person"}, want: protocol.App{Reach: protocol.ReachPerson}},
		{name: "no declaration"},
	} {
		for source, app := range map[string]string{"source": "path: .", "image": "image: " + image + "\n  descriptor: server.json"} {
			t.Run(test.name+"/"+source, func(t *testing.T) {
				document := descriptorDocument("alpha")
				if test.metadata != nil {
					document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": test.metadata}}
				}
				path := filepath.Join(t.TempDir(), "server.json")
				writeDescriptor(t, path, document)
				testfiles.Write(t, filepath.Dir(path), map[string]string{manifestFileName: "apps:\n- name: alpha\n  " + app + "\n  access: {server: {}}\n"})
				parsed, err := resolveManifestFile(filepath.Join(filepath.Dir(path), manifestFileName))
				if err != nil {
					t.Fatal(err)
				}
				resolved, err := resolveManifestGraph(t.Context(), parsed)
				if err != nil {
					t.Fatal(err)
				}
				got, want := resolved.Apps[0].resolved, test.want
				if source == "image" {
					want.Image = image
				}
				if diff := cmp.Diff(want, protocol.App{Image: got.Image, Egress: got.Egress, Reach: got.Reach}); diff != "" {
					t.Fatalf("effective metadata (-want +got):\n%s", diff)
				}
			})
		}
	}
}

func TestManifestRegistries(t *testing.T) {
	const acme = "https://registry.acme.example"
	for _, test := range []struct {
		name, field string
		source      bool
		want        []string
	}{
		{name: "named registries", field: "\n  registries: [" + protocol.MCPRegistryOrigin + "]", want: []string{protocol.MCPRegistryOrigin}},
		{name: "no registry", field: "\n  registries: []", want: []string{}},
		{name: "registries left out"},
		{name: "APP=SOURCE keeps the production app's registries", source: true, want: []string{acme}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			var parsed manifestSpec
			var err error
			if test.source {
				_, err = parsed.selectApps([]string{"alpha=" + dir})
			} else {
				testfiles.Write(t, dir, map[string]string{manifestFileName: "apps:\n- name: alpha\n  path: .\n  access: {server: {}}" + test.field + "\n"})
				parsed, err = resolveManifestFile(filepath.Join(dir, manifestFileName))
			}
			if err != nil {
				t.Fatal(err)
			}
			parsed.deployed = map[string]protocol.App{"alpha": {
				Name: "alpha", Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}, Registries: []string{acme},
			}}
			resolved, err := resolveManifestGraph(t.Context(), parsed)
			if err != nil {
				t.Fatal(err)
			}
			if got := resolved.Apps[0].resolved.Registries; !cmp.Equal(got, test.want) {
				t.Fatalf("registries = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestManifestWellKnown(t *testing.T) {
	for _, test := range []struct {
		name, fields, problem string
		want                  []string
	}{
		{
			name: "named by an app at /", fields: "\n  mount: /\n  wellKnown: [oauth-protected-resource, oauth-authorization-server]",
			want: []string{"oauth-protected-resource", "oauth-authorization-server"},
		},
		{name: "left out", fields: "\n  mount: /"},
		{name: "named by an app elsewhere", fields: "\n  wellKnown: [api-catalog]", problem: "serves well-known URIs only when mounted at /"},
		{name: "a path", fields: "\n  mount: /\n  wellKnown: [oauth-protected-resource/mcp]", problem: "wellKnown"},
		{name: "the installation's", fields: "\n  mount: /\n  wellKnown: [holon]", problem: "describes the installation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			testfiles.Write(t, dir, map[string]string{manifestFileName: "apps:\n- name: alpha\n  path: .\n  access: {server: {}}" + test.fields + "\n"})
			parsed, err := resolveManifestFile(filepath.Join(dir, manifestFileName))
			var resolved manifestSpec
			if err == nil {
				resolved, err = resolveManifestGraph(t.Context(), parsed)
			}
			if test.problem != "" {
				if err == nil || !strings.Contains(err.Error(), test.problem) {
					t.Fatalf("error = %v, want one naming %q", err, test.problem)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := resolved.declarations()[0].WellKnown; !cmp.Equal(got, test.want) {
				t.Fatalf("wellKnown = %#v, want %#v", got, test.want)
			}
		})
	}
}

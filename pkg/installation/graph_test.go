package installation

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const manifestFixture = "apps:\n  - name: alpha\n    path: ./alpha\n  - name: beta\n    path: ./beta\n"

func withHolonMeta(doc, holon map[string]any) map[string]any {
	doc["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": holon}}
	return doc
}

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
	root := t.TempDir()
	t.Chdir(root)
	ref := protocol.RegistryRef{Name: "io.github.acme/beta", Version: "1.4.2", Registry: "http://127.0.0.1:1"}
	alpha := withHolonMeta(descriptorDocument("alpha"), map[string]any{"requires": map[string]protocol.RegistryRef{"beta": ref}})
	delete(alpha, "packages")
	alpha["remotes"] = []any{map[string]any{"type": "streamable-http", "url": "https://mcp.example/mcp"}}
	writeDescriptor(t, filepath.Join(root, "alpha/server.json"), alpha)
	delete(beta["packages"].([]any)[0].(map[string]any), "identifier")
	beta["remotes"] = []any{map[string]any{"type": "streamable-http", "url": "https://mcp.example/mcp"}}
	writeDescriptor(t, filepath.Join(root, "beta/server.json"), beta)
	manifest := manifestSpec{Apps: []manifestApp{{Name: "alpha", Path: filepath.Join(root, "alpha")}, {Name: "beta", Path: filepath.Join(root, "beta")}}}
	if _, err := resolveManifestGraph(t.Context(), manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Apps[1] = manifestApp{Name: "beta", source: typegen.Endpoint("https://beta.example/mcp")}
	if _, err := resolveManifestGraph(t.Context(), manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Apps[1] = manifestApp{Name: "beta", Path: filepath.Join(root, "beta")}
	writeDescriptor(t, filepath.Join(root, "beta-cycle/server.json"), withHolonMeta(descriptorDocument("beta"), map[string]any{
		"requires": map[string]protocol.RegistryRef{"alpha": {Name: "io.github.acme/alpha", Version: "1.4.2"}},
	}))
	writeDescriptor(t, filepath.Join(root, "unknown-reach/server.json"), withHolonMeta(descriptorDocument("invalid"), map[string]any{"reach": "everyone"}))
	for _, test := range []struct {
		name, want string
		change     func(*manifestSpec)
	}{
		{"missing directory", "missing", func(p *manifestSpec) { p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "missing")}} }},
		{"file source", "example path must be a directory", func(p *manifestSpec) { p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "beta/server.json")}} }},
		{"unknown reach", "example descriptor: sh.holon metadata", func(p *manifestSpec) { p.Apps = []manifestApp{{Name: "example", Path: filepath.Join(root, "unknown-reach")}} }},
		{"dependency cycle", "cycle", func(p *manifestSpec) { p.Apps[1].Path = filepath.Join(root, "beta-cycle") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := manifest
			invalid.Apps = slices.Clone(manifest.Apps)
			test.change(&invalid)
			_, err := resolveManifestGraph(t.Context(), invalid)
			assertErr(t, err, test.want)
		})
	}
}

func TestRequirementsNeverAddApps(t *testing.T) {
	root := t.TempDir()
	for name, requirement := range map[string]any{"alpha": map[string]string{"url": "https://zeta.example/mcp"}, "beta": map[string]bool{"mayAct": true}} {
		writeDescriptor(t, filepath.Join(root, name, "server.json"), withHolonMeta(descriptorDocument(name), map[string]any{"requires": map[string]any{"zeta": requirement}}))
	}
	resolved, err := resolveManifestGraph(t.Context(), manifestSpec{
		Apps: []manifestApp{{Name: "beta", Path: filepath.Join(root, "beta")}, {Name: "alpha", Path: filepath.Join(root, "alpha")}},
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
		name, mount, problem string
		metadata             map[string]any
		want                 protocol.App
	}{
		{name: "app deny all", metadata: map[string]any{"egress": []any{}}, want: protocol.App{Egress: protocol.Egress{}}},
		{name: "person reach", metadata: map[string]any{"reach": "person"}, want: protocol.App{Reach: protocol.ReachPerson}},
		{name: "well-known URIs of an app at /", mount: "/", metadata: map[string]any{"wellKnown": []string{"oauth-protected-resource", "oauth-authorization-server"}}, want: protocol.App{WellKnown: []string{"oauth-protected-resource", "oauth-authorization-server"}}},
		{name: "well-known URIs of an app elsewhere", metadata: map[string]any{"wellKnown": []string{"api-catalog"}}, problem: "serves well-known URIs only when mounted at /"},
		{name: "well-known path", mount: "/", metadata: map[string]any{"wellKnown": []string{"oauth-protected-resource/mcp"}}, problem: "one lowercase path segment"},
		{name: "the installation's well-known URI", mount: "/", metadata: map[string]any{"wellKnown": []string{"holon"}}, problem: "describes the installation"},
		{name: "no declaration"},
	} {
		for source, app := range map[string]string{"source": "path: .", "image": "image: " + image + "\n  descriptor: server.json"} {
			t.Run(test.name+"/"+source, func(t *testing.T) {
				document := descriptorDocument("alpha")
				if test.metadata != nil {
					withHolonMeta(document, test.metadata)
				}
				dir := t.TempDir()
				writeDescriptor(t, filepath.Join(dir, "server.json"), document)
				if test.mount != "" {
					app += "\n  mount: " + test.mount
				}
				testfiles.Write(t, dir, map[string]string{manifestFileName: "apps:\n- name: alpha\n  " + app + "\n"})
				parsed, err := resolveManifestFile(filepath.Join(dir, manifestFileName))
				if err != nil {
					t.Fatal(err)
				}
				resolved, err := resolveManifestGraph(t.Context(), parsed)
				assertErr(t, err, test.problem)
				if test.problem != "" {
					return
				}
				got, want := resolved.Apps[0].resolved, test.want
				if source == "image" {
					want.Image = image
				}
				if diff := cmp.Diff(want, protocol.App{Image: got.Image, Egress: got.Egress, Reach: got.Reach, WellKnown: got.WellKnown}); diff != "" {
					t.Fatalf("effective metadata (-want +got):\n%s", diff)
				}
			})
		}
	}
}

func TestRegistryDeploymentSelection(t *testing.T) {
	oci := json.RawMessage(`{"registryType":"oci","identifier":"ghcr.io/acme/example:1.0.0","transport":{"type":"stdio"}}`)
	httpOCI := json.RawMessage(`{"registryType":"oci","identifier":"ghcr.io/acme/example:1.0.0","transport":{"type":"streamable-http","url":"http://127.0.0.1:8082/mcp"}}`)
	invalidHTTP := json.RawMessage(`{"registryType":"oci","identifier":"ghcr.io/acme/example:1.0.0","transport":{"type":"streamable-http","url":"http://localhost:8082/mcp?tenant=west"}}`)
	remote := mcpregistry.Transport{Type: "streamable-http", URL: "https://mcp.example/mcp"}
	type deployment struct {
		image string
		port  int32
	}
	for _, test := range []struct {
		name     string
		packages []json.RawMessage
		remotes  []mcpregistry.Transport
		want     *deployment
		rejected string
	}{
		{"package beside a remote", []json.RawMessage{oci}, []mcpregistry.Transport{remote}, &deployment{"ghcr.io/acme/example:1.0.0", 3000}, ""},
		{"infer HTTP OCI", []json.RawMessage{httpOCI}, nil, &deployment{"ghcr.io/acme/example:1.0.0", 8082}, ""},
		{"HTTP endpoint Holon cannot reach", []json.RawMessage{invalidHTTP}, nil, nil, "transport.url must be"},
		{"invalid HTTP package is still a candidate", []json.RawMessage{invalidHTTP, oci}, nil, nil, "ambiguous"},
		{"remotes only", nil, []mcpregistry.Transport{remote}, nil, remote.URL},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := descriptorDocument("example")
			document["packages"], document["remotes"] = test.packages, test.remotes
			manifest, err := resolveManifestGraph(t.Context(), manifestSpec{Apps: []manifestApp{{Name: "example", source: typegen.Registry(descriptorRegistry(t, document))}}})
			assertErr(t, err, test.rejected)
			if test.want != nil {
				if app := manifest.Apps[0].resolved; (deployment{app.Image, app.Port}) != *test.want {
					t.Fatalf("deployment = %+v, want %+v", app, *test.want)
				}
			}
		})
	}
}

func TestManifestValidationAndDefaults(t *testing.T) {
	for _, test := range []struct{ name, fields, want string }{
		{"missing source", "path: ''", "declare exactly one of path or image"},
		{"absolute path", "path: /app", "relative directory"},
		{"registry source", "path: ./alpha\nregistry: {name: io.github.acme/app, version: '1.0.0'}", "unknown field registry"},
		{"tagged image", "image: ghcr.io/acme/alpha:latest", "sha256 digest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseManifest([]byte("apps:\n  - name: alpha\n    "+strings.ReplaceAll(test.fields, "\n", "\n    ")), "fixture")
			assertErr(t, err, test.want)
		})
	}
	if _, err := parseManifest([]byte(strings.Replace(manifestFixture, "name: alpha", "name: api", 1)), "fixture"); err == nil {
		t.Fatal("accepted a reserved app name")
	}
	for _, test := range []struct {
		files []string
		want  string
	}{
		{[]string{manifestFileName, "holon.yml"}, manifestFileName},
		{[]string{"holon.yml"}, "holon.yml"},
	} {
		root := t.TempDir()
		t.Chdir(root)
		for _, file := range test.files {
			testfiles.Write(t, root, map[string]string{file: manifestFixture})
		}
		if manifest, err := resolveManifestFile(""); err != nil || filepath.Base(manifest.file) != test.want {
			t.Fatalf("read %q: %v, want %s", manifest.file, err, test.want)
		}
	}
}

func TestServerJSONSchema(t *testing.T) {
	const descriptor = `{"name":"io.github.acme/app","version":"1.0.0","packages":[],"_meta":{"other.publisher":{"custom":true},"io.modelcontextprotocol.registry/publisher-provided":{"other.extension":{},"sh.holon":{"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0"}},"egress":[{"host":"{API_HOST}","ports":[443]}]}}}}`
	generated, err := ServerJSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	document, err := jsonschema.UnmarshalJSON(bytes.NewReader(generated))
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("server", document); err != nil {
		t.Fatal(err)
	}
	schema := compiler.MustCompile("server")
	const orderReq = `"orders":{"name":"io.github.acme/orders","version":"1.0.0"}`
	for _, test := range []struct {
		name, from, to string
		valid          bool
	}{
		{"standard fields and Holon metadata", "", "", true},
		{"null dependencies", `"requires":{` + orderReq + `}`, `"requires":null`, true},
		{"null egress", `"egress":[{"host":"{API_HOST}","ports":[443]}]`, `"egress":null`, false},
		{"unknown Holon field", `"sh.holon":{`, `"sh.holon":{"unknown":true,`, false},
		{"person reach", `"sh.holon":{`, `"sh.holon":{"reach":"person",`, true},
		{"unknown reach", `"sh.holon":{`, `"sh.holon":{"reach":"everyone",`, false},
		{"well-known URIs", `"sh.holon":{`, `"sh.holon":{"wellKnown":["oauth-protected-resource"],`, true},
		{"well-known path", `"sh.holon":{`, `"sh.holon":{"wellKnown":["oauth-protected-resource/mcp"],`, false},
		{"missing dependency version", orderReq, `"orders":{"name":"io.github.acme/orders"}`, false},
		{"project app", orderReq, `"orders":{}`, true},
		{"project app that may act", orderReq, `"orders":{"mayAct":true}`, true},
		{"published dependency that may act", `"version":"1.0.0"}`, `"version":"1.0.0","mayAct":true}`, true},
		{"dependency url", orderReq, `"orders":{"url":"https://orders.example/mcp"}`, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			doc := descriptor
			if test.from != "" {
				doc = strings.Replace(descriptor, test.from, test.to, 1)
			}
			value, err := jsonschema.UnmarshalJSON(strings.NewReader(doc))
			if err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(value); (err == nil) != test.valid {
				t.Fatalf("schema valid=%t: %v", test.valid, err)
			}
		})
	}
}

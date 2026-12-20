package mcpregistry

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/holon-sh/protocol"
)

func TestSelectPackage(t *testing.T) {
	ociA := Package{RegistryType: "oci", Identifier: "ghcr.io/acme/a:1.0.0"}
	ociB := Package{RegistryType: "oci", Identifier: "ghcr.io/acme/b:1.0.0"}
	npm := Package{RegistryType: "npm", Identifier: "@acme/a"}
	nuget := Package{RegistryType: "nuget", Identifier: "Acme.A"}
	for _, test := range []struct {
		name      string
		packages  []Package
		selection protocol.PackageSelection
		want      string
	}{
		{name: "registry type", packages: []Package{ociA, npm}, selection: protocol.PackageSelection{RegistryType: "npm"}, want: npm.Identifier},
		{name: "identifier", packages: []Package{ociA, ociB}, selection: protocol.PackageSelection{RegistryType: "oci", Identifier: ociB.Identifier}, want: ociB.Identifier},
		{name: "only OCI, npm and PyPI", packages: []Package{nuget}, selection: protocol.PackageSelection{RegistryType: "nuget"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := SelectPackage(&Descriptor{Packages: test.packages}, test.selection)
			if got.Identifier != test.want || (err == nil) != (test.want != "") {
				t.Fatalf("SelectPackage = %q, %v; want %q", got.Identifier, err, test.want)
			}
		})
	}
}

func descriptorPackage(t *testing.T, fields string) Package {
	t.Helper()
	var pkg Package
	if err := json.Unmarshal([]byte(`{"registryType":"oci","identifier":"example","transport":{"type":"stdio"},`+fields+`}`), &pkg); err != nil {
		t.Fatal(err)
	}
	return pkg
}

func TestPackageInputs(t *testing.T) {
	pkg := descriptorPackage(t, `"environmentVariables":[{"name":"TOKEN","isSecret":true},{"name":"REGION","isRequired":true,"choices":["us","eu"]},
		{"name":"HOST","default":"0.0.0.0"},{"name":"KEY_FILE","format":"filepath"},{"name":"MODE","value":"stdio"},{"name":"EMPTY","default":""},
		{"name":"API_URL","value":"https://{tenant}.example.com","isRequired":true,"variables":{"tenant":{}}}],
		"packageArguments":[{"type":"named","name":"--mode","value":"read-only"},{"type":"named","name":"--project","isRequired":true},
		{"type":"named","name":"--api-token","isRequired":true,"isSecret":true},{"type":"named","name":"--zone","isRepeated":true},
		{"type":"named","name":"--port","isRequired":true,"default":"9001"},{"type":"named","name":"--unused"},{"type":"named","name":"-p"},
		{"type":"positional","value":"https://ecs.{region}.api.aws/mcp","variables":{"region":{"default":"us-east-1"}}},
		{"type":"positional","valueHint":"repoRoot"},{"type":"positional","valueHint":"suffix","default":""}],
		"runtimeArguments":[{"type":"named","name":"-v","value":"{dir}:/data","variables":{"dir":{}}},{"type":"named","name":"-e","value":"REGION"},
		{"type":"named","name":"-e","value":"RUNTIME_CONFIG={\"mode\":\"readonly\"}"},
		{"type":"named","name":"-e","value":"SESSION={session}","variables":{"session":{"isSecret":true}}}]`)
	pkg.Transport = Transport{Type: "streamable-http", URL: "http://{HOST}:{--port}/mcp"}
	if port, err := pkg.Port(); err != nil || port != 9001 {
		t.Fatalf("port = %d, %v", port, err)
	}
	app, err := pkg.App()
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.App{
		Env: map[string]protocol.Input{
			"TOKEN": {IsSecret: true}, "REGION": {IsRequired: true}, "HOST": {Default: new("0.0.0.0")}, "KEY_FILE": {},
			"MODE": {Value: new("stdio")}, "EMPTY": {Default: new("")}, "RUNTIME_CONFIG": {Value: new(`{"mode":"readonly"}`)},
			"tenant": {IsRequired: true}, "session": {IsSecret: true}, "region": {Default: new("us-east-1")},
			"PROJECT": {IsRequired: true}, "API_TOKEN": {IsRequired: true, IsSecret: true}, "ZONE": {},
			"PORT": {IsRequired: true, Default: new("9001")}, "UNUSED": {}, "P": {IsRequired: true}, "REPO_ROOT": {IsRequired: true},
			"SUFFIX": {Default: new("")},
		},
		EnvTemplates: map[string]protocol.Template{"API_URL": "https://{tenant}.example.com", "SESSION": "{session}"},
		Args: []protocol.Template{
			"--mode=read-only", "--project={PROJECT}", "--api-token={API_TOKEN}", "--zone={ZONE}", "--port={PORT}", "--unused={UNUSED}",
			"-p", "{P}", "https://ecs.{region}.api.aws/mcp", "{REPO_ROOT}", "{SUFFIX}",
		},
	}
	if diff := cmp.Diff(want, app); diff != "" {
		t.Fatalf("app (-want +got):\n%s", diff)
	}
	pkg.Transport.URL = "http://localhost:{PORT}/mcp"
	if _, err := pkg.Port(); err == nil {
		t.Fatal("port without a published value accepted")
	}
}

func TestPackageInputRejections(t *testing.T) {
	for _, test := range []struct {
		name, fields, want string
	}{
		{name: "variable name", fields: `"environmentVariables":[{"name":"URL","value":"{region-name}","variables":{"region-name":{}}}]`, want: "invalid environment name"},
		{name: "secret literal", fields: `"environmentVariables":[{"name":"TOKEN","isSecret":true,"value":"do-not-print"}]`, want: "secret store"},
		{name: "invalid runtime environment value", fields: `"runtimeArguments":[{"type":"named","name":"-e","value":"TOKEN=do-not-print\u0000"}]`, want: "without NUL"},
		{name: "undeclared placeholder", fields: `"packageArguments":[{"type":"positional","value":"{UNDECLARED}"}]`, want: "declared inputs"},
		{name: "positional without hint", fields: `"packageArguments":[{"type":"positional","default":"unresolved"}]`, want: "requires valueHint"},
		{
			name: "argument input conflicts with environment", fields: `"environmentVariables":[{"name":"TOKEN"}],"packageArguments":[{"type":"named","name":"--token","isSecret":true}]`,
			want: "unique environment name",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := descriptorPackage(t, test.fields).App()
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "do-not-print") {
				t.Fatalf("expected %s without values: %v", test.want, err)
			}
		})
	}
}

func TestFetch(t *testing.T) {
	record := `{"server":{"name":"com.example/analytics","version":"1.0.0","_meta":{"` + PublisherMetadata + `":{"sh.holon":{"future":true,"requires":{"search":{"name":"com.example/search","version":"1.0.0","headers":[]}}}}}}}`
	for _, test := range []struct {
		name, body, want string
		status           int
	}{
		{"metadata from a newer Holon", record, "", 200},
		{"wrong identity", strings.ReplaceAll(record, "1.0.0", "2.0.0"), "different server name or version", 200},
		{"oversized descriptor", record + strings.Repeat(" ", MaxDescriptorBytes), "limit", 200},
		{"unavailable", record, "HTTP 503", 503},
		{"redirect off a valid registry", "", "must be an HTTPS URL", 302},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://registry.example/")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			descriptor, err := Fetch(t.Context(), nil, protocol.RegistryRef{Name: "com.example/analytics", Version: "1.0.0", Registry: server.URL})
			if test.want == "" && err == nil && descriptor.Requires["search"].Name == "com.example/search" {
				return
			}
			if test.want == "" || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q, got %+v, %v", test.want, descriptor, err)
			}
		})
	}
}

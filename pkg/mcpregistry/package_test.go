package mcpregistry

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/protocol"
)

func TestFetch(t *testing.T) {
	record := `{"server":{"name":"com.example/analytics","version":"1.0.0","_meta":{"` + PublisherMetadata + `":{"sh.holon":{"future":true,"requires":{"search":{"name":"com.example/search","version":"1.0.0","headers":[]}}}}}}}`
	for _, test := range []struct {
		name, body string
		status     int
		valid      bool
	}{
		{"metadata from a newer Holon", record, 200, true},
		{"wrong identity", strings.ReplaceAll(record, "1.0.0", "2.0.0"), 200, false},
		{"oversized descriptor", record + strings.Repeat(" ", MaxDescriptorBytes), 200, false},
		{"unavailable", record, 503, false},
		{"redirect off a valid registry", record, 302, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.status == 302 && r.URL.Path != "/ok" {
					w.Header().Set("Location", strings.Replace(server.URL, "http://", "http://user:pass@", 1)+"/ok")
					w.WriteHeader(302)
					return
				}
				if r.URL.Path != "/ok" {
					w.WriteHeader(test.status)
				}
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			descriptor, err := Fetch(t.Context(), nil, protocol.RegistryRef{Name: "com.example/analytics", Version: "1.0.0", Registry: server.URL})
			if (err == nil) != test.valid || test.valid && descriptor.Requires["search"].Name != "com.example/search" {
				t.Fatalf("Fetch = %+v, %v; valid=%t", descriptor, err, test.valid)
			}
		})
	}
}

func TestSelectPackage(t *testing.T) {
	ociA, ociB := Package{RegistryType: "oci", Identifier: "ghcr.io/acme/a:1.0.0"}, Package{RegistryType: "oci", Identifier: "ghcr.io/acme/b:1.0.0"}
	npm, nuget := Package{RegistryType: "npm", Identifier: "@acme/a"}, Package{RegistryType: "nuget", Identifier: "Acme.A"}
	for _, test := range []struct {
		name      string
		packages  []Package
		selection protocol.PackageSelection
		want      string
	}{
		{"registry type", []Package{ociA, npm}, protocol.PackageSelection{RegistryType: "npm"}, npm.Identifier},
		{"identifier", []Package{ociA, ociB}, protocol.PackageSelection{RegistryType: "oci", Identifier: ociB.Identifier}, ociB.Identifier},
		{"only OCI, npm and PyPI", []Package{nuget}, protocol.PackageSelection{RegistryType: "nuget"}, ""},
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
	if !reflect.DeepEqual(want, app) {
		t.Fatalf("app = %+v\nwant  %+v", app, want)
	}
	pkg.Transport.URL = "http://localhost:{PORT}/mcp"
	if _, err := pkg.Port(); err == nil {
		t.Fatal("port without a published value accepted")
	}
}

func TestPackageInputRejections(t *testing.T) {
	for _, test := range []struct{ name, fields string }{
		{"variable name", `"environmentVariables":[{"name":"URL","value":"{region-name}","variables":{"region-name":{}}}]`},
		{"undeclared placeholder", `"packageArguments":[{"type":"positional","value":"{UNDECLARED}"}]`},
		{"positional without hint", `"packageArguments":[{"type":"positional","default":"unresolved"}]`},
		{"argument input conflicts with environment", `"environmentVariables":[{"name":"TOKEN"}],"packageArguments":[{"type":"named","name":"--token","isSecret":true}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if app, err := descriptorPackage(t, test.fields).App(); err == nil {
				t.Fatalf("App accepted invalid package: %+v", app)
			}
		})
	}
}

func TestDescriptorBindingsAndProvider(t *testing.T) {
	doc := func(extra, holon string) []byte {
		return []byte(`{"name":"com.example/app","version":"1.0.0","description":"App"` + extra + `,"_meta":{"` + PublisherMetadata + `":{"sh.holon":{` + holon + `}}}}`)
	}
	var tooMany []string
	for i := range 65 {
		tooMany = append(tooMany, fmt.Sprintf(`"db-%d"`, i))
	}
	for _, tc := range []struct {
		name, extra, holon string
		wantBindings       []string
		wantProvider       bool
		wantErr            bool
	}{
		{name: "sorted bindings", holon: `"bindings":["redis","postgres"]`, wantBindings: []string{"postgres", "redis"}},
		{name: "source binding provider", holon: `"bindingProvider":true`, wantProvider: true},
		{name: "oci binding provider", extra: `,"packages":[{"registryType":"oci","identifier":"ghcr.io/acme/db:1.0.0","transport":{"type":"streamable-http","url":"http://localhost:3000/mcp"}}]`, holon: `"bindingProvider":true`, wantProvider: true},
		{name: "invalid binding name", holon: `"bindings":["Bad_Name"]`, wantErr: true},
		{name: "duplicate binding", holon: `"bindings":["db","db"]`, wantErr: true},
		{name: "too many bindings", holon: `"bindings":[` + strings.Join(tooMany, ",") + `]`, wantErr: true},
		{name: "requires and bindings overlap", holon: `"requires":{"db":{}},"bindings":["db"]`, wantErr: true},
		{name: "binding provider with wellKnown", holon: `"bindingProvider":true,"wellKnown":["oauth-protected-resource"]`, wantErr: true},
		{name: "remote-only binding provider", extra: `,"remotes":[{"type":"streamable-http","url":"https://db.example/mcp"}]`, holon: `"bindingProvider":true`, wantErr: true},
		{name: "remote with oci binding provider", extra: `,"remotes":[{"type":"streamable-http","url":"https://db.example/mcp"}],"packages":[{"registryType":"oci","identifier":"ghcr.io/acme/db:1.0.0","transport":{"type":"streamable-http","url":"http://localhost:3000/mcp"}}]`, holon: `"bindingProvider":true`, wantProvider: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := doc(tc.extra, tc.holon)
			for _, parse := range []func([]byte) (*Descriptor, error){ParseDescriptor, ParseLocalDescriptor} {
				d, err := parse(data)
				if (err != nil) != tc.wantErr {
					t.Fatalf("parse = %v, want err=%t", err, tc.wantErr)
				}
				if tc.wantErr {
					continue
				}
				var rt protocol.BuildRuntime
				d.Declare(&rt)
				if !slices.Equal(rt.Bindings, tc.wantBindings) || rt.BindingProvider != tc.wantProvider {
					t.Fatalf("Declare = bindings %v provider %t; want %v %t", rt.Bindings, rt.BindingProvider, tc.wantBindings, tc.wantProvider)
				}
			}
		})
	}
}

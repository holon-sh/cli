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
	oci := `,"packages":[{"registryType":"oci","identifier":"ghcr.io/acme/db:1.0.0","transport":{"type":"streamable-http","url":"http://localhost:3000/mcp"}}]`
	remote := `,"remotes":[{"type":"streamable-http","url":"https://db.example/mcp"}]`
	for _, tc := range []struct {
		name, extra, holon string
		wantBindings       []string
		wantProvider       bool
		wantErr            bool
	}{
		{"sorted bindings", "", `"bindings":["redis","postgres"]`, []string{"postgres", "redis"}, false, false},
		{"source binding", "", `"binding":true`, nil, true, false},
		{"remote with oci binding", remote + oci, `"binding":true`, nil, true, false},
		{"invalid binding name", "", `"bindings":["Bad_Name"]`, nil, false, true},
		{"duplicate binding", "", `"bindings":["db","db"]`, nil, false, true},
		{"too many bindings", "", `"bindings":[` + strings.Join(tooMany, ",") + `]`, nil, false, true},
		{"requires and bindings overlap", "", `"requires":{"db":{}},"bindings":["db"]`, nil, false, true},
		{"settings on a binding", "", `"bindings":["db"],"bindingSettings":{"db":{"connection_limit":5}}`, []string{"db"}, false, false},
		{"settings on an app it does not bind", "", `"bindings":["db"],"bindingSettings":{"cache":{"connection_limit":5}}`, nil, false, true},
		{"setting that is not a whole number", "", `"bindings":["db"],"bindingSettings":{"db":{"connection_limit":"5"}}`, nil, false, true},
		{"null setting", "", `"bindings":["db"],"bindingSettings":{"db":{"connection_limit":null}}`, nil, false, true},
		{"binding with wellKnown", "", `"binding":true,"wellKnown":["oauth-protected-resource"]`, nil, false, true},
		{"remote-only binding", remote, `"binding":true`, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := ParseLocalDescriptor(doc(tc.extra, tc.holon))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ParseLocalDescriptor = %v, want err=%t", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			var rt protocol.BuildRuntime
			d.Declare(&rt)
			if !slices.Equal(rt.Bindings, tc.wantBindings) || rt.Binding != tc.wantProvider {
				t.Fatalf("Declare = %v/%t, want %v/%t", rt.Bindings, rt.Binding, tc.wantBindings, tc.wantProvider)
			}
			if want := strings.Contains(tc.holon, "bindingSettings"); (rt.BindingSettings["db"]["connection_limit"] == 5) != want {
				t.Fatalf("Declare binding settings = %v, want set=%t", rt.BindingSettings, want)
			}
		})
	}
}

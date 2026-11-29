package mcpregistry

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/holon-sh/protocol"
)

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
	app, err := pkg.App(map[string]Value{
		"--project": {Value: new("two words; $(no-shell)")}, "--api-token": {Secret: "API_TOKEN"}, "--zone": {Value: new("")},
	}, RunConfig{})
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.App{
		Env: map[string]protocol.Input{
			"TOKEN": {IsSecret: true}, "REGION": {IsRequired: true}, "HOST": {Default: new("0.0.0.0")}, "KEY_FILE": {},
			"MODE": {Value: new("stdio")}, "EMPTY": {Default: new("")}, "RUNTIME_CONFIG": {Value: new(`{"mode":"readonly"}`)},
			"tenant": {IsRequired: true}, "session": {IsSecret: true}, "region": {Default: new("us-east-1")},
			"PROJECT": {Value: new("two words; $(no-shell)")}, "API_TOKEN": {IsRequired: true, IsSecret: true}, "ZONE": {Value: new("")},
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
		values             map[string]Value
	}{
		{name: "variable name", fields: `"environmentVariables":[{"name":"URL","value":"{region-name}","variables":{"region-name":{}}}]`, want: "invalid environment name"},
		{name: "secret literal", fields: `"environmentVariables":[{"name":"TOKEN","isSecret":true,"value":"do-not-print"}]`, want: "secret store"},
		{name: "invalid runtime environment value", fields: `"runtimeArguments":[{"type":"named","name":"-e","value":"TOKEN=do-not-print\u0000"}]`, want: "without NUL"},
		{
			name: "fixed value", fields: `"packageArguments":[{"type":"named","name":"--mode","value":"fixed"}]`,
			values: map[string]Value{"--mode": {Value: new("MODE")}}, want: "unknown argument",
		},
		{name: "undeclared placeholder", fields: `"packageArguments":[{"type":"positional","value":"{UNDECLARED}"}]`, want: "declared inputs"},
		{name: "positional without hint", fields: `"packageArguments":[{"type":"positional","default":"unresolved"}]`, want: "requires valueHint"},
		{
			name: "secret argument", fields: `"packageArguments":[{"type":"named","name":"--token","isSecret":true}]`,
			values: map[string]Value{"--token": {Value: new("do-not-print")}}, want: "requires a secret reference",
		},
		{
			name: "invalid argument text", fields: `"packageArguments":[{"type":"named","name":"--text"}]`,
			values: map[string]Value{"--text": {Value: new("do-not-print\n")}}, want: "single-line",
		},
		{
			name: "secret reference for non-secret input", fields: `"packageArguments":[{"type":"named","name":"--token"}]`,
			values: map[string]Value{"--token": {Secret: "TOKEN"}}, want: "isSecret",
		},
		{
			name: "argument input conflicts with environment", fields: `"environmentVariables":[{"name":"TOKEN"}],"packageArguments":[{"type":"named","name":"--token","isSecret":true}]`,
			want: "unique environment name",
		},
		{
			name: "secret reference to another input", fields: `"packageArguments":[{"type":"named","name":"--token","isSecret":true}]`,
			values: map[string]Value{"--token": {Secret: "OTHER"}}, want: "must name the input TOKEN",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := descriptorPackage(t, test.fields).App(test.values, RunConfig{})
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "do-not-print") {
				t.Fatalf("expected %s without values: %v", test.want, err)
			}
		})
	}
}

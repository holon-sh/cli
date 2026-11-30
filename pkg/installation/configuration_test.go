package installation

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func TestConfigurationCommands(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	testfiles.Write(t, dir, map[string]string{manifestFileName: "invalid: project"})
	h := newRunHarness(t)
	var sent []string
	h.control.Handle([]string{protocol.ToolSetValue, protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, strings.TrimSuffix(r.Host, h.baseHost)+" "+installationtest.ToolName(r)+" "+string(body))
		installationtest.WriteJSON(w, struct{}{})
	})
	h.control.Handle([]string{protocol.ToolGetEgress, protocol.ToolSetEgress}, nil, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, strings.TrimSuffix(r.Host, h.baseHost)+" "+installationtest.ToolName(r)+" "+string(body))
		var input protocol.SetEgressRequest
		_ = json.Unmarshal(body, &input)
		installationtest.WriteJSON(w, protocol.EgressResponse{AppEgressPolicy: input.Policy, Revision: "1"})
	})
	h.start(t)
	var out bytes.Buffer
	for _, args := range [][]string{
		{"config", "set", "alpha", "API_URL", "https://example.test"},
		{"config", "delete", "alpha", "API_URL", "--env", "prod"},
		{"egress", "set", "alpha", "api.example.com:443"},
		{"egress", "set", "alpha"},
		{"egress", "delete", "*"},
	} {
		if err := executeCommand(t.Context(), args, &out, nil, h.run); err != nil {
			t.Fatal(err)
		}
	}
	if err := executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY", "--session", "s-one"}, strings.NewReader("piped-secret\n"), &out, nil, h.run); err != nil {
		t.Fatal(err)
	}
	if err := executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("\n"), nil, nil, h.run); err == nil ||
		!strings.Contains(err.Error(), "secret value is empty") {
		t.Fatalf("empty secret: %v", err)
	}
	if err := executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("sensitive\n\n"), nil, nil, h.run); err == nil ||
		strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("invalid value diagnostics: %v", err)
	}
	want := []string{
		`dev. set_value {"apps":["alpha"],"kind":"config","variable":"API_URL","value":"https://example.test"}`,
		`admin. delete_value {"apps":["alpha"],"kind":"config","variable":"API_URL"}`,
		`admin. get_egress {"app":"alpha"}`,
		`admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[{"host":"api.example.com","ports":[443]}]}}`,
		`admin. get_egress {"app":"alpha"}`,
		`admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[]}}`,
		`admin. get_egress {"app":"*"}`,
		`admin. set_egress {"app":"*","expectedRevision":"1","policy":{}}`,
		`dev. set_value {"session":"s-one","apps":["alpha"],"kind":"secret","variable":"API_KEY","value":"piped-secret"}`,
	}
	if !slices.Equal(sent, want) {
		t.Fatalf("sent = %q, want %q", sent, want)
	}
	for _, scope := range []string{
		"config API_URL for alpha in development on", "config API_URL for alpha in production", "secret API_KEY for alpha in dev session s-one",
		"no egress", "none set",
	} {
		if !strings.Contains(out.String(), scope) {
			t.Fatalf("stdout = %q, want %q", out.String(), scope)
		}
	}
}

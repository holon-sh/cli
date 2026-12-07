package installation

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func TestRegistriesCommandsActOnProduction(t *testing.T) {
	const official, acme = protocol.MCPRegistryOrigin, "https://registry.acme.example"
	app := func(name string) protocol.App {
		return protocol.App{
			Name:   name,
			Image:  "registry.example/" + name + "@sha256:" + strings.Repeat("a", 64),
			Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		}
	}
	production := protocol.SessionResponse{
		Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{app("weather"), app("demo")},
		Listings: []protocol.Listing{{App: "weather", Name: "com.example/weather", Version: "1.2.0", Registries: []string{official, acme}}},
	}
	h := newRunHarness(t)
	var updates []string
	h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		var input protocol.SessionRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Session != protocol.ProductionName {
			t.Errorf("get_session %+v: %v", input, err)
		}
		installationtest.WriteJSON(w, production)
	})
	h.control.Handle([]string{protocol.ToolUpdateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		var input protocol.UpdateSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		registries, _ := json.Marshal(input.Desired.Apps[0].Registries)
		updates = append(updates, input.Session+" "+input.Desired.Apps[0].Name+" "+string(registries))
		installationtest.WriteJSON(w, protocol.SessionResponse{Name: input.Session, Revision: "2"})
	})
	h.start(t)
	for _, test := range []struct {
		name    string
		args    []string
		updates []string
		output  []string
		err     string
	}{
		{
			name: "an app's listing in each registry", args: []string{"registries", "get", "weather"},
			output: []string{"weather com.example/weather 1.2.0 " + official + "\n", "weather com.example/weather 1.2.0 " + acme + "\n"},
		},
		{name: "an app no registry lists", args: []string{"registries", "get", "demo"}, output: []string{"demo - - -\n"}},
		{
			name: "registries named for an app", args: []string{"registries", "set", "demo", official, acme},
			updates: []string{`production demo ["` + official + `","` + acme + `"]`},
		},
		{name: "no registry named for an app", args: []string{"registries", "set", "demo"}, updates: []string{"production demo []"}},
		{name: "an app's registries removed", args: []string{"registries", "delete", "demo"}, updates: []string{"production demo null"}},
		{name: "a registry that is not HTTPS", args: []string{"registries", "set", "demo", "http://registry.acme.example"}, err: "HTTPS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			updates = nil
			var out bytes.Buffer
			err := executeCommand(t.Context(), test.args, &out, nil, h.run)
			if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
				t.Fatalf("holon %v: err=%v, want %q", test.args, err, test.err)
			}
			if !slices.Equal(updates, test.updates) {
				t.Errorf("holon %v: updates=%q, want %q", test.args, updates, test.updates)
			}
			output := columnGap.ReplaceAllString(out.String(), " ")
			for _, want := range test.output {
				if !strings.Contains(output, want) {
					t.Errorf("holon %v: output=%q, want %q", test.args, output, want)
				}
			}
		})
	}
}

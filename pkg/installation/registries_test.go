package installation

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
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
	demo := app("demo")
	demo.Release = &protocol.Release{Name: "com.example/demo", Version: "1.0.0"}
	demo.Registries = []string{acme}
	production := protocol.SessionResponse{
		Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{app("weather"), demo, app("unlisted")},
		Listings: []protocol.Listing{
			{App: "weather", Name: "com.example/weather", Version: "1.2.0", Registries: []string{official, acme}},
			{App: "unlisted", Name: "com.example/unlisted", Version: "0.1.0"},
		},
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
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var input protocol.UpdateSessionRequest
		var raw struct {
			Desired struct {
				Apps []map[string]json.RawMessage `json:"apps"`
			} `json:"desired"`
		}
		if err := json.Unmarshal(body, &input); err != nil || json.Unmarshal(body, &raw) != nil {
			t.Error(err)
			return
		}
		if input.ExpectedRevision != "1" || len(input.Remove) != 0 || len(input.Desired.Apps) != 1 {
			t.Errorf("update_session = %+v", input)
			return
		}
		got := input.Desired.Apps[0]
		if got.Image != demo.Image || !reflect.DeepEqual(got.Access, demo.Access) || got.Release != nil {
			t.Errorf("updated app = %+v", got)
		}
		field := "omitted"
		if value, ok := raw.Desired.Apps[0]["registries"]; ok {
			field = string(value)
		}
		updates = append(updates, input.Session+" "+got.Name+" "+field)
		var listings []protocol.Listing
		if got.Registries == nil {
			listings = []protocol.Listing{{App: got.Name, Name: "com.example/demo", Version: "1.0.0", Registries: []string{official}}}
		}
		installationtest.WriteJSON(w, protocol.SessionResponse{Name: input.Session, Revision: "2", Listings: listings})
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
		{name: "a listing with no registries", args: []string{"registries", "get", "unlisted"}, output: []string{"unlisted com.example/unlisted 0.1.0 -\n"}},
		{
			name: "registries named for an app", args: []string{"registries", "set", "demo", official, acme},
			updates: []string{`production demo ["` + official + `","` + acme + `"]`},
			output:  []string{"demo - - -\n"},
		},
		{
			name: "no registry named for an app", args: []string{"registries", "set", "demo"},
			updates: []string{"production demo []"},
			output:  []string{"demo - - -\n"},
		},
		{
			name: "an app's registries removed", args: []string{"registries", "delete", "demo"},
			updates: []string{"production demo omitted"},
			output:  []string{"demo com.example/demo 1.0.0 " + official + "\n"},
		},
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

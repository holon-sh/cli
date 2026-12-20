package installation

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	testingclock "k8s.io/utils/clock/testing"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

var columnGap = regexp.MustCompile(` {2,}`)

func TestAppCommandsDefaultToEveryDevelopmentSession(t *testing.T) {
	called := testApp("chat")
	called.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{"other"}}}
	sessions := []protocol.SessionResponse{
		{
			Name: "s-one", Revision: "1", Apps: []protocol.App{testApp("chat"), testApp("other")}, ExpiresAt: "2026-11-10T12:08:20Z",
			Endpoints: []protocol.SessionEndpoint{{Name: "chat", URL: "https://s-one.example/chat/mcp"}},
		},
		{Name: "s-two", Revision: "1", Apps: []protocol.App{called, {Name: "draft", Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
		{Name: "s-three", Revision: "1", Apps: []protocol.App{testApp("other"), {Name: "hf", Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
		{Name: "s-empty", Revision: "1", Apps: []protocol.App{}, ExpiresAt: "2026-11-11T11:59:00Z"},
	}
	h := newRunHarness(t)
	var updates []string
	var hookFailure string
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"items": sessions})
	})
	h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		input := decodeJSON[protocol.GetSessionRequest](t, r)
		if input.Revision != "" {
			removed := protocol.SessionResponse{Name: input.Session, Revision: "3", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}}
			if hookFailure != "" {
				removed.Operation = &protocol.LifecycleOperation{ID: "remove"}
				removed.Lifecycle = &protocol.LifecycleStatus{ID: "remove", Phase: protocol.PhaseFailed, Hook: "pre-delete", Message: hookFailure}
			}
			installationtest.WriteJSON(w, removed)
			return
		}
		for _, session := range sessions {
			if session.Name == input.Session {
				installationtest.WriteJSON(w, session)
			}
		}
	})
	h.control.Handle([]string{protocol.ToolUpdateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		input := decodeJSON[protocol.UpdateSessionRequest](t, r)
		update := input.Session + " remove=" + strings.Join(input.Remove, ",")
		for _, app := range input.Desired.Apps {
			update += " " + app.Name + ":" + accessSummary(app.Access)
		}
		updates = append(updates, update)
		installationtest.WriteJSON(w, protocol.SessionResponse{Name: input.Session, Revision: "2"})
	})
	h.start(t)
	h.run.Clock = testingclock.NewFakeClock(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	for _, test := range []struct {
		args        []string
		hookFailure string
		updates     []string
		output      []string
		err         string
	}{
		{
			// Every session lists, with its expiry, including one whose apps were all removed.
			args: []string{"app", "list"},
			output: []string{
				"s-one 8m chat https://s-one.example/chat/mcp image registry.example/chat@",
				"s-one 8m other - ", "s-two - chat", "s-two - draft - source",
				"s-three - hf - remote huggingface.co public huggingface.co:443", "s-empty 23h59m -\n",
			},
		},
		{args: []string{"access", "set", "chat", "oauth", "app:chat:read"}, updates: []string{"s-one remove= chat:oauth app:chat:read", "s-two remove= chat:oauth app:chat:read (callers: other)"}, output: []string{"chat access in dev session s-one: ", "chat access in dev session s-two: "}},
		{args: []string{"app", "remove", "chat"}, updates: []string{"s-one remove=chat", "s-two remove=chat"}, output: []string{"Removed chat from dev session s-one.", "Removed chat from dev session s-two."}},
		{args: []string{"app", "remove", "chat", "--session", "s-two"}, hookFailure: "BackoffLimitExceeded", updates: []string{"s-two remove=chat"}, err: "pre-delete: BackoffLimitExceeded"},
		{args: []string{"app", "get", "chat"}, output: []string{"# dev session s-one", "# dev session s-two"}},
		{args: []string{"access", "set", "chat", "public", "--callers", "finance,live"}, updates: []string{"s-one remove= chat:public (callers: finance live)", "s-two remove= chat:public (callers: finance live)"}},
		{args: []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""}, updates: []string{"s-two remove= chat:public (callers: none)"}},
		{args: []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"}, updates: []string{"s-two remove= chat:oauth"}},
		{args: []string{"app", "get", "missing"}, err: "app missing is not in any development session"},
		{args: []string{"access", "delete", "chat/send_message"}, err: "dev session s-one: chat/send_message has no rule"},
	} {
		updates, hookFailure = nil, test.hookFailure
		var out bytes.Buffer
		err := executeCommand(t.Context(), test.args, &out, nil, h.run)
		assertErr(t, err, test.err)
		if err != nil && out.Len() != 0 || !slices.Equal(updates, test.updates) {
			t.Fatalf("holon %v: updates=%q (want %q) err=%v out=%q", test.args, updates, test.updates, err, out.String())
		}
		output := columnGap.ReplaceAllString(out.String(), " ")
		for _, want := range test.output {
			if !strings.Contains(output, want) {
				t.Fatalf("holon %v: output=%q, want %q", test.args, output, want)
			}
		}
	}
}

func TestRegistriesCommandsActOnProduction(t *testing.T) {
	const official, acme = protocol.MCPRegistryOrigin, "https://registry.acme.example"
	demo := testApp("demo")
	demo.Release, demo.Registries = &protocol.Release{Name: "com.example/demo", Version: "1.0.0"}, []string{acme}
	production := protocol.SessionResponse{
		Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{testApp("weather"), demo},
		Listings: []protocol.Listing{{App: "weather", Name: "com.example/weather", Version: "1.2.0", Registries: []string{official, acme}}},
	}
	h := newRunHarness(t)
	var updates []string
	h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		if input := decodeJSON[protocol.SessionRequest](t, r); input.Session != protocol.ProductionName {
			t.Errorf("get_session %+v", input)
		}
		installationtest.WriteJSON(w, production)
	})
	h.control.Handle([]string{protocol.ToolUpdateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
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
		name, err       string
		args, updates   []string
		output          []string
	}{
		{name: "an app's listing in each registry", args: []string{"registries", "get", "weather"}, output: []string{"weather com.example/weather 1.2.0 " + official + "\n", "weather com.example/weather 1.2.0 " + acme + "\n"}},
		{name: "an app no registry lists", args: []string{"registries", "get", "demo"}, output: []string{"demo - - -\n"}},
		{name: "registries named for an app", args: []string{"registries", "set", "demo", official, acme}, updates: []string{`production demo ["` + official + `","` + acme + `"]`}, output: []string{"demo - - -\n"}},
		{name: "no registry named for an app", args: []string{"registries", "set", "demo"}, updates: []string{"production demo []"}, output: []string{"demo - - -\n"}},
		{name: "an app's registries removed", args: []string{"registries", "delete", "demo"}, updates: []string{"production demo omitted"}, output: []string{"demo com.example/demo 1.0.0 " + official + "\n"}},
		{name: "a registry that is not HTTPS", args: []string{"registries", "set", "demo", "http://registry.acme.example"}, err: "HTTPS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			updates = nil
			var out bytes.Buffer
			assertErr(t, executeCommand(t.Context(), test.args, &out, nil, h.run), test.err)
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

func TestConfigurationCommands(t *testing.T) {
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
	assertErr(t, executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("\n"), nil, nil, h.run), "secret value is empty")
	if err := executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("sensitive\n\n"), nil, nil, h.run); err == nil || strings.Contains(err.Error(), "sensitive") {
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
	for _, scope := range []string{"config API_URL for alpha in development on", "config API_URL for alpha in production", "secret API_KEY for alpha in dev session s-one", "no egress", "none set"} {
		if !strings.Contains(out.String(), scope) {
			t.Fatalf("stdout = %q, want %q", out.String(), scope)
		}
	}
}

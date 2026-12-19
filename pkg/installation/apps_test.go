package installation

import (
	"bytes"
	"encoding/json"
	"net/http"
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

func TestAppCommands(t *testing.T) {
	const official, acme = protocol.MCPRegistryOrigin, "https://registry.acme.example"
	app := func(name string) protocol.App {
		return protocol.App{
			Name:   name,
			Image:  "registry.example/" + name + "@sha256:" + strings.Repeat("a", 64),
			Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		}
	}
	called := app("chat")
	called.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{"other"}}}
	sessions := []protocol.SessionResponse{
		{
			Name: "s-one", Revision: "1", Apps: []protocol.App{app("chat"), app("other")}, ExpiresAt: "2026-11-10T12:08:20Z",
			Endpoints: []protocol.SessionEndpoint{{Name: "chat", URL: "https://s-one.example/chat/mcp"}},
		},
		{Name: "s-two", Revision: "1", Apps: []protocol.App{called, {
			Name: "draft", Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		}}},
		{Name: "s-three", Revision: "1", Apps: []protocol.App{app("other"), {
			Name: "hf", Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		}}},
		{Name: "s-empty", Revision: "1", Apps: []protocol.App{}, ExpiresAt: "2026-11-11T11:59:00Z"},
	}
	demo, hosted := app("demo"), app("hosted")
	demo.Release, demo.Registries = &protocol.Release{Name: "com.example/demo", Version: "1.0.0"}, []string{acme}
	hosted.Access.Server.OAuth, hosted.Registries = &protocol.OAuthRequirement{Scopes: []string{"app:hosted:read"}}, []string{}
	production := protocol.SessionResponse{
		Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{app("weather"), demo, hosted},
		Listings: []protocol.Listing{{App: "weather", Name: "com.example/weather", Version: "1.2.0", Registries: []string{official, acme}}},
	}
	h := newRunHarness(t)
	var updates []string
	var hookFailure string
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"items": sessions})
	})
	h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		var input protocol.GetSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		if input.Revision != "" {
			removed := protocol.SessionResponse{Name: input.Session, Revision: "3", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}}
			if hookFailure != "" {
				removed.Operation = &protocol.LifecycleOperation{ID: "remove"}
				removed.Lifecycle = &protocol.LifecycleStatus{ID: "remove", Phase: protocol.PhaseFailed, Hook: "pre-delete", Message: hookFailure}
			}
			installationtest.WriteJSON(w, removed)
			return
		}
		for _, session := range append(sessions, production) {
			if session.Name == input.Session {
				installationtest.WriteJSON(w, session)
				return
			}
		}
		http.NotFound(w, r)
	})
	h.control.Handle([]string{protocol.ToolDeleteSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		updates = append(updates, "delete "+installationtest.ToolArguments(r)["session"].(string))
		installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
	})
	h.control.Handle([]string{protocol.ToolUpdateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Session, ExpectedRevision string
			Remove                    []string
			Desired                   struct{ Apps []map[string]json.RawMessage }
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ExpectedRevision != "1" {
			t.Errorf("update = %+v, %v", input, err)
		}
		response := protocol.SessionResponse{Name: input.Session, Revision: "2"}
		update := input.Session + " remove=" + strings.Join(input.Remove, ",")
		for _, app := range input.Desired.Apps {
			if app["image"] == nil && app["remote"] == nil {
				t.Errorf("updated app without its image: %s", app)
			}
			if app["registries"] == nil {
				response.Listings = []protocol.Listing{{App: "demo", Name: "com.example/demo", Version: "1.0.0", Registries: []string{official}}}
			}
			delete(app, "image")
			fields, _ := json.Marshal(app)
			update += " " + string(fields)
		}
		updates = append(updates, update)
		installationtest.WriteJSON(w, response)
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
				"s-one 8m other - ",
				"s-two - chat",
				"s-two - draft - source",
				"s-three - hf - remote huggingface.co public huggingface.co:443",
				"s-empty 23h59m -\n",
			},
		},
		{
			args:    []string{"access", "set", "chat", "oauth", "app:chat:read"},
			updates: []string{`s-one remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]}}},"name":"chat"}`, `s-two remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]},"callers":["other"]}},"name":"chat"}`},
			output:  []string{"chat access in dev session s-one: ", "chat access in dev session s-two: "},
		},
		{
			args:    []string{"app", "remove", "chat"},
			updates: []string{"s-one remove=chat", "s-two remove=chat"},
			output:  []string{"Removed chat from dev session s-one.", "Removed chat from dev session s-two."},
		},
		{
			args:        []string{"app", "remove", "chat", "--session", "s-two"},
			hookFailure: "BackoffLimitExceeded",
			updates:     []string{"s-two remove=chat"},
			err:         "pre-delete: BackoffLimitExceeded",
		},
		{
			args:   []string{"app", "get", "chat"},
			output: []string{"# dev session s-one", "# dev session s-two"},
		},
		{
			args:    []string{"access", "set", "chat", "public", "--callers", "finance,live"},
			updates: []string{`s-one remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`, `s-two remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`},
		},
		{
			args:    []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""},
			updates: []string{`s-two remove= {"access":{"server":{"callers":[]}},"name":"chat"}`},
		},
		{
			args:    []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"},
			updates: []string{`s-two remove= {"access":{"server":{"oauth":{}}},"name":"chat"}`},
		},
		{args: []string{"app", "get", "missing"}, err: "app missing is not in any development session"},
		{args: []string{"session", "delete", "s-one"}, updates: []string{"delete s-one"}},
		{args: []string{"session", "delete", "s-gone"}},
		{
			args:   []string{"registries", "get", "weather"},
			output: []string{"weather com.example/weather 1.2.0 " + official + "\n", "weather com.example/weather 1.2.0 " + acme + "\n"},
		},
		{args: []string{"registries", "get", "demo"}, output: []string{"demo - - -\n"}},
		{
			args:    []string{"registries", "set", "demo", official, acme},
			updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":["` + official + `","` + acme + `"]}`},
		},
		{args: []string{"registries", "set", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":[]}`}},
		{
			args:    []string{"registries", "delete", "demo"},
			updates: []string{`production remove= {"access":{"server":{}},"name":"demo"}`},
			output:  []string{"demo com.example/demo 1.0.0 " + official + "\n"},
		},
		{args: []string{"registries", "set", "demo", "http://registry.acme.example"}, err: "HTTPS"},
		{
			args: []string{"deploy", "hosted=https://mcp.example/mcp", "fresh=https://mcp.example/mcp"},
			updates: []string{`production remove= {"access":{"server":{"oauth":{}}},"name":"fresh","remote":{"url":"https://mcp.example/mcp"}}` +
				` {"access":{"server":{"oauth":{"scopes":["app:hosted:read"]}}},"name":"hosted","registries":[],"remote":{"url":"https://mcp.example/mcp"}}`},
		},
		{args: []string{"access", "delete", "chat/send_message"}, err: "dev session s-one: chat/send_message has no rule"},
	} {
		updates, hookFailure = nil, test.hookFailure
		var out bytes.Buffer
		err := executeCommand(t.Context(), test.args, &out, nil, h.run)
		if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
			t.Fatalf("holon %v: err=%v, want %q", test.args, err, test.err)
		}
		if err != nil && out.Len() != 0 {
			t.Fatalf("holon %v failed after printing %q", test.args, out.String())
		}
		if !slices.Equal(updates, test.updates) {
			t.Fatalf("holon %v: updates=%q, want %q", test.args, updates, test.updates)
		}
		output := columnGap.ReplaceAllString(out.String(), " ")
		for _, want := range test.output {
			if !strings.Contains(output, want) {
				t.Fatalf("holon %v: output=%q, want %q", test.args, output, want)
			}
		}
	}
}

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

func TestAppCommandsDefaultToEveryDevelopmentSession(t *testing.T) {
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
	h := newRunHarness(t)
	var updates []string
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"items": sessions})
	})
	h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		var input protocol.SessionRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		for _, session := range sessions {
			if session.Name == input.Session {
				installationtest.WriteJSON(w, session)
			}
		}
	})
	h.control.Handle([]string{protocol.ToolUpdateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		var input protocol.UpdateSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
			return
		}
		update := input.Session + " remove=" + strings.Join(input.Remove, ",")
		for _, app := range input.Desired.Apps {
			update += " " + app.Name + ":" + accessSummary(app.Access)
		}
		updates = append(updates, update)
		installationtest.WriteJSON(w, protocol.SessionResponse{
			Name: input.Session, Revision: "2", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
		})
	})
	h.start(t)
	h.run.Clock = testingclock.NewFakeClock(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	for _, test := range []struct {
		args    []string
		updates []string
		output  []string
		err     string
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
			updates: []string{"s-one remove= chat:oauth app:chat:read", "s-two remove= chat:oauth app:chat:read (callers: other)"},
			output:  []string{"chat access in dev session s-one: ", "chat access in dev session s-two: "},
		},
		{
			args:    []string{"app", "remove", "chat"},
			updates: []string{"s-one remove=chat", "s-two remove=chat"},
			output:  []string{"Removed chat from dev session s-one.", "Removed chat from dev session s-two."},
		},
		{
			args:   []string{"app", "get", "chat"},
			output: []string{"# dev session s-one", "# dev session s-two"},
		},
		{
			args:    []string{"access", "set", "chat", "public", "--session", "s-two"},
			updates: []string{"s-two remove= chat:public (callers: other)"},
			output:  []string{"chat access in dev session s-two: public (callers: other)"},
		},
		{
			args:    []string{"access", "set", "chat", "public", "--callers", "finance,live"},
			updates: []string{"s-one remove= chat:public (callers: finance live)", "s-two remove= chat:public (callers: finance live)"},
		},
		{
			args:    []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""},
			updates: []string{"s-two remove= chat:public (callers: none)"},
		},
		{
			args:    []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"},
			updates: []string{"s-two remove= chat:oauth"},
		},
		{args: []string{"app", "get", "missing"}, err: "app missing is not in any development session"},
		{args: []string{"access", "delete", "chat/send_message"}, err: "dev session s-one: chat/send_message has no rule"},
	} {
		updates = nil
		var out bytes.Buffer
		err := executeCommand(t.Context(), test.args, &out, nil, h.run)
		if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
			t.Fatalf("holon %v: err=%v, want %q", test.args, err, test.err)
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

func TestAppRemoveWaitsForTheDeleteHook(t *testing.T) {
	for _, test := range []struct {
		name, phase, message, err string
	}{
		{name: "hook succeeds", phase: protocol.PhaseSucceeded},
		{
			name: "hook fails", phase: protocol.PhaseFailed, message: "hook failed: BackoffLimitExceeded",
			err: "pre-delete: hook failed: BackoffLimitExceeded",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			operation := &protocol.LifecycleOperation{ID: "remove"}
			running := protocol.LifecycleStatus{ID: "remove", Phase: protocol.PhaseRunning, App: "chat", Hook: "pre-delete"}
			finished := running
			finished.Phase, finished.Message = test.phase, test.message
			ready := []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}
			states := map[string]protocol.SessionResponse{
				"":  {Revision: "1", Generation: 1, Apps: []protocol.App{{Name: "chat"}}, Conditions: ready},
				"1": {Revision: "2", Generation: 2, Operation: operation},
				"2": {Revision: "3", Generation: 2, Operation: operation, Lifecycle: &running},
				"3": {Revision: "4", Generation: 2, Operation: operation, Lifecycle: &finished, Conditions: ready},
			}
			h := newRunHarness(t)
			h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: h.server.URL, UID: "test-installation"}})
			})
			h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": protocol.ProductionName},
				func(w http.ResponseWriter, r *http.Request) {
					seen, _ := installationtest.ToolArguments(r)["revision"].(string)
					if installationtest.ToolName(r) == protocol.ToolUpdateSession {
						seen = "1"
					}
					state, ok := states[seen]
					if !ok {
						t.Errorf("unexpected session revision %q", seen)
						http.Error(w, "unknown revision", http.StatusBadRequest)
						return
					}
					state.Name = protocol.ProductionName
					installationtest.WriteJSON(w, state)
				})
			h.start(t)
			var out bytes.Buffer
			err := executeCommand(t.Context(), []string{"app", "remove", "chat", "--env", "prod"}, &out, &out, h.run)
			if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) {
				t.Fatalf("err=%v, want %q", err, test.err)
			}
			shown := strings.Index(out.String(), "Running pre-delete for chat\n")
			removed := strings.Index(out.String(), "Removed chat from production.\n")
			if shown < 0 || test.err == "" && removed < shown || test.err != "" && removed >= 0 {
				t.Fatalf("output=%q", out.String())
			}
		})
	}
}

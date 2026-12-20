package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"golang.org/x/oauth2"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

var columnGap = regexp.MustCompile(` {2,}`)

func TestAppCommands(t *testing.T) {
	const official, acme = protocol.MCPRegistryOrigin, "https://registry.acme.example"
	app := func(name string) protocol.App {
		return protocol.App{
			Name: name, Image: "registry.example/" + name + "@sha256:" + strings.Repeat("a", 64),
			Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		}
	}
	called := app("chat")
	called.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{"other"}}}
	sessions := []protocol.SessionResponse{
		{Name: "s-one", Revision: "1", Apps: []protocol.App{app("chat"), app("other")}, ExpiresAt: "2026-11-10T12:08:20Z", Endpoints: []protocol.SessionEndpoint{{Name: "chat", URL: "https://s-one.example/chat/mcp"}}},
		{Name: "s-two", Revision: "1", Apps: []protocol.App{called, {Name: "draft", Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
		{Name: "s-three", Revision: "1", Apps: []protocol.App{app("other"), {Name: "hf", Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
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
		for _, s := range append(sessions, production) {
			if s.Name == input.Session {
				installationtest.WriteJSON(w, s)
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
		resp := protocol.SessionResponse{Name: input.Session, Revision: "2"}
		update := input.Session + " remove=" + strings.Join(input.Remove, ",")
		for _, a := range input.Desired.Apps {
			if a["image"] == nil && a["remote"] == nil {
				t.Errorf("updated app without its image: %s", a)
			}
			if a["registries"] == nil {
				resp.Listings = []protocol.Listing{{App: "demo", Name: "com.example/demo", Version: "1.0.0", Registries: []string{official}}}
			}
			delete(a, "image")
			fields, _ := json.Marshal(a)
			update += " " + string(fields)
		}
		updates = append(updates, update)
		installationtest.WriteJSON(w, resp)
	})
	h.start(t)
	h.run.Clock = testingclock.NewFakeClock(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		args, updates, output []string
		hookFailure, err      string
	}{
		{
			args: []string{"app", "list"},
			output: []string{
				"s-one 8m chat https://s-one.example/chat/mcp image registry.example/chat@",
				"s-one 8m other - ", "s-two - chat", "s-two - draft - source",
				"s-three - hf - remote huggingface.co public huggingface.co:443", "s-empty 23h59m -\n",
			},
		},
		{
			args:    []string{"access", "set", "chat", "oauth", "app:chat:read"},
			updates: []string{`s-one remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]}}},"name":"chat"}`, `s-two remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]},"callers":["other"]}},"name":"chat"}`},
			output:  []string{"chat access in dev session s-one: ", "chat access in dev session s-two: "},
		},
		{
			args: []string{"app", "remove", "chat"}, updates: []string{"s-one remove=chat", "s-two remove=chat"},
			output: []string{"Removed chat from dev session s-one.", "Removed chat from dev session s-two."},
		},
		{args: []string{"app", "remove", "chat", "--session", "s-two"}, hookFailure: "BackoffLimitExceeded", updates: []string{"s-two remove=chat"}, err: "pre-delete: BackoffLimitExceeded"},
		{args: []string{"app", "get", "chat"}, output: []string{"# dev session s-one", "# dev session s-two"}},
		{
			args:    []string{"access", "set", "chat", "public", "--callers", "finance,live"},
			updates: []string{`s-one remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`, `s-two remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`},
		},
		{args: []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""}, updates: []string{`s-two remove= {"access":{"server":{"callers":[]}},"name":"chat"}`}},
		{args: []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"}, updates: []string{`s-two remove= {"access":{"server":{"oauth":{}}},"name":"chat"}`}},
		{args: []string{"app", "get", "missing"}, err: "app missing is not in any development session"},
		{args: []string{"session", "delete", "s-one"}, updates: []string{"delete s-one"}},
		{args: []string{"session", "delete", "s-gone"}},
		{args: []string{"registries", "get", "weather"}, output: []string{"weather com.example/weather 1.2.0 " + official + "\n", "weather com.example/weather 1.2.0 " + acme + "\n"}},
		{args: []string{"registries", "get", "demo"}, output: []string{"demo - - -\n"}},
		{args: []string{"registries", "set", "demo", official, acme}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":["` + official + `","` + acme + `"]}`}},
		{args: []string{"registries", "set", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":[]}`}},
		{args: []string{"registries", "delete", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo"}`}, output: []string{"demo com.example/demo 1.0.0 " + official + "\n"}},
		{args: []string{"registries", "set", "demo", "http://registry.acme.example"}, err: "HTTPS"},
		{
			args: []string{"deploy", "hosted=https://mcp.example/mcp", "fresh=https://mcp.example/mcp"},
			updates: []string{`production remove= {"access":{"server":{"oauth":{}}},"name":"fresh","remote":{"url":"https://mcp.example/mcp"}}` +
				` {"access":{"server":{"oauth":{"scopes":["app:hosted:read"]}}},"name":"hosted","registries":[],"remote":{"url":"https://mcp.example/mcp"}}`},
		},
		{args: []string{"access", "delete", "chat/send_message"}, err: "dev session s-one: chat/send_message has no rule"},
	} {
		updates, hookFailure = nil, tc.hookFailure
		var out bytes.Buffer
		err := executeCommand(t.Context(), tc.args, &out, nil, h.run)
		wantErr(t, err, tc.err)
		if err != nil && out.Len() != 0 {
			t.Fatalf("holon %v failed after printing %q", tc.args, out.String())
		}
		if !slices.Equal(updates, tc.updates) {
			t.Fatalf("holon %v: updates=%q, want %q", tc.args, updates, tc.updates)
		}
		output := columnGap.ReplaceAllString(out.String(), " ")
		for _, want := range tc.output {
			if !strings.Contains(output, want) {
				t.Fatalf("holon %v: output=%q, want %q", tc.args, output, want)
			}
		}
	}
}

func TestConfigurationCommands(t *testing.T) {
	h := newRunHarness(t)
	var sent []string
	h.control.Handle([]string{protocol.ToolSetValue, protocol.ToolDeleteValue, protocol.ToolGetEgress, protocol.ToolSetEgress}, nil, func(w http.ResponseWriter, r *http.Request) {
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
		noErr(t, executeCommand(t.Context(), args, &out, nil, h.run))
	}
	noErr(t, executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY", "--session", "s-one"}, strings.NewReader("piped-secret\n"), &out, nil, h.run))
	wantErr(t, executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("\n"), nil, nil, h.run), "secret value is empty")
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

func TestLogs(t *testing.T) {
	const traceback = "Tool 'boom' raised an unexpected exception\nTraceback (most recent call last):\nRuntimeError: boom"
	h := newRunHarness(t)
	h.control.Handle([]string{protocol.ToolGetLogs}, map[string]string{"session": "production"}, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"records": []map[string]string{
			{"time": "2026-11-09T10:00:00.2Z", "app": "alpha", "body": traceback, "traceId": "aaaa"},
		}})
	})
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"items": []protocol.SessionResponse{
			{Name: "gentle-otter-482", Apps: []protocol.App{{Name: "alpha"}}}, {Name: "quiet-heron-7"},
		}})
	})
	for _, session := range []string{"gentle-otter-482", "quiet-heron-7"} {
		h.mux.HandleFunc("GET /sessions/"+session+"/logs", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "2026-11-09T10:00:00.1Z  alpha "+session+"\n")
		})
	}
	h.start(t)
	var out bytes.Buffer
	noErr(t, executeCommand(t.Context(), []string{"logs", "alpha", "--env", "prod"}, &out, nil, h.run))
	local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format("15:04:05")
	if want := local + "  alpha " + traceback + " trace_id=aaaa\n"; out.String() != want {
		t.Fatalf("production = %q, want %q", out.String(), want)
	}
	ctx, cancel := context.WithCancel(t.Context())
	followed := &installationtest.ObservedOutput{OnWrite: func(string) { cancel() }}
	if err := executeCommand(ctx, []string{"logs", "alpha", "-f"}, followed, nil, h.run); !errors.Is(err, context.Canceled) {
		t.Fatalf("follow = %v", err)
	}
	if want := local + "  alpha gentle-otter-482\n"; followed.String() != want {
		t.Fatalf("followed = %q, want %q", followed.String(), want)
	}
	wantErr(t, executeCommand(t.Context(), []string{"logs"}, nil, nil, h.run), "choose a development session with --session: gentle-otter-482, quiet-heron-7")
}

func TestStreamLogsResumesAfterOutages(t *testing.T) {
	t.Parallel()
	const (
		first  = "2026-11-07T10:00:00.1Z INFO alpha started \t\n"
		second = "2026-11-07T10:00:00.2Z INFO alpha multi-line\n  continued\n"
		third  = "2026-11-07T10:00:00.3Z INFO alpha resumed\n"
	)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var refreshes int
		var since []string
		mux := http.NewServeMux()
		installationtest.MountDeviceAuth(t, mux, func() string { return "https://apps.example.test/" }, nil, 0, 0, func(w http.ResponseWriter, _ *http.Request) {
			if refreshes++; refreshes == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			installationtest.WriteJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access", "expires_in": 3600})
		})
		mux.HandleFunc("GET /sessions/alpha/logs", func(w http.ResponseWriter, r *http.Request) {
			since = append(since, r.URL.Query().Get("since"))
			w.Header().Set(protocol.HeaderContentType, protocol.MIMETextPlain)
			body := first + second
			if len(since) > 1 {
				body += third
			}
			_, _ = io.WriteString(w, body)
		})
		transport := installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			return rec.Result(), nil
		})
		client, err := NewClient(t.Context(), ClientConfig{Origin: "https://apps.example.test", ConfigDir: t.TempDir(), HTTPClient: transport})
		noErr(t, err)
		seedAdminCredentials(t, client, oauth2.Token{AccessToken: "expired", RefreshToken: "refresh", TokenType: "Bearer", Expiry: time.Now()})
		output := &installationtest.ObservedOutput{OnWrite: func(text string) {
			if strings.Contains(text, "resumed") {
				cancel()
			}
		}}
		input := protocol.SessionLogsRequest{AppRequest: protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: "alpha"}}, Since: "5m"}
		if err := client.StreamLogs(ctx, input, output); !errors.Is(err, context.Canceled) {
			t.Fatalf("stream error = %v", err)
		}
		if !slices.Equal(since, []string{"5m", "2026-11-07T10:00:00.2Z"}) {
			t.Fatalf("resumed with since = %q", since)
		}
		if got := output.String(); strings.Count(got, "started \t\n") != 1 || strings.Count(got, "continued") != 1 || !strings.Contains(got, "resumed") {
			t.Fatalf("output = %q", got)
		}
	})
}

func TestServerJSONSchema(t *testing.T) {
	generated, err := ServerJSONSchema()
	noErr(t, err)
	var schema jsonschema.Schema
	noErr(t, json.Unmarshal(generated, &schema))
	resolved, err := schema.Resolve(nil)
	noErr(t, err)
	for _, tc := range []struct {
		holon string
		valid bool
	}{
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0"}},"egress":[{"host":"{API_HOST}","ports":[443]}]`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0","mayAct":true}}`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders"}}`, false},
		{`"requires":{"orders":{"url":"https://orders.example/mcp"}}`, true},
		{`"requires":{"orders":{"mayAct":true}}`, true},
		{`"requires":{"orders":{}}`, true},
		{`"requires":null`, true},
		{`"requires":{},"egress":null`, false},
		{`"requires":{},"unknown":true`, false},
		{`"requires":{},"reach":"person"`, true},
		{`"requires":{},"reach":"everyone"`, false},
		{`"requires":{},"wellKnown":["oauth-protected-resource"]`, true},
		{`"requires":{},"wellKnown":["oauth-protected-resource/mcp"]`, false},
	} {
		var value any
		noErr(t, json.Unmarshal([]byte(`{"name":"io.github.acme/app","version":"1.0.0","packages":[],"_meta":{"other.publisher":{"custom":true},`+
			`"io.modelcontextprotocol.registry/publisher-provided":{"other.extension":{},"sh.holon":{`+tc.holon+`}}}}`), &value))
		if err := resolved.Validate(value); (err == nil) != tc.valid {
			t.Errorf("%s: valid=%t: %v", tc.holon, tc.valid, err)
		}
	}
}

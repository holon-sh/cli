package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
)

func TestLogin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, bearer string
		down         bool
	}{
		{name: "identity provider", bearer: "Bearer access-secret"},
		{name: "identity provider unreachable at logout", bearer: "Bearer access-secret", down: true},
		{name: "authentication disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			var server *httptest.Server
			var revoked, refreshes []string
			var down, forApps atomic.Bool
			if tc.bearer == "" {
				mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
				})
			} else {
				mountDeviceAuth(t, mux, func() string { return server.URL + "/" }, func(r *http.Request) {
					if r.URL.Path == "/revoke" {
						revoked = append(revoked, r.FormValue("token"))
					}
				}, 120, 1, func(w http.ResponseWriter, r *http.Request) {
					if forApps.Load() {
						refreshes = append(refreshes, r.FormValue("refresh_token")+"|"+r.FormValue("resource"))
						writeJSON(w, map[string]any{
							"token_type": "Bearer", "access_token": r.FormValue("resource") + strings.Repeat("=", 4<<10),
							"refresh_token": fmt.Sprintf("refresh-%d", len(refreshes)), "expires_in": 3600,
						})
						return
					}
					writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-secret", "refresh_token": "refresh-0", "expires_in": 120})
				})
			}
			control := newControlFixtures(t, mux)
			control.Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(protocol.HeaderAuthorization); got != tc.bearer {
					t.Errorf("authorization = %q, want %q", got, tc.bearer)
				}
				writeJSON(w, struct{}{})
			})
			control.Handle([]string{protocol.ToolGetIdentity}, nil, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, map[string]any{"identity": map[string]any{
					"issuer": "https://identity.example", "subject": "user-1", "scopes": []string{},
					"profile": map[string]any{"name": "Dev", "email": "dev@example.com"},
				}})
			})
			server = httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)
			base := originClient(server)
			config := commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir(), HTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
				if down.Load() {
					return nil, errors.New("unreachable")
				}
				return base.Transport.RoundTrip(r)
			})}}
			var output, progress strings.Builder
			for _, args := range [][]string{{"login", server.URL}, {"login"}, {"config", "delete", "chat", "REGION", "--env", "prod"}} {
				ok(t, executeCommand(t.Context(), args, &output, &progress, config))
			}
			if tc.bearer != "" && !strings.Contains(progress.String(), "ABCD-EFGH") {
				t.Fatalf("device instructions: %q", progress.String())
			}
			signedIn := "Connected to " + server.URL + " (authentication disabled)\n"
			if tc.bearer != "" {
				signedIn = "Signed in to " + server.URL + " as dev@example.com\n"
			}
			if !strings.Contains(progress.String(), signedIn) {
				t.Fatalf("progress = %q, want %q", progress.String(), signedIn)
			}
			for _, secret := range []string{"access-secret", "device-secret", "refresh-0"} {
				if strings.Contains(output.String()+progress.String(), secret) {
					t.Fatal("login exposed a credential")
				}
			}
			if tc.bearer != "" && !tc.down {
				forApps.Store(true)
				session := must(protocol.SessionAudience(server.URL, protocol.ModeDevelopment, "calm-fox-42"))(t)
				endpoints := []string{"https://example.com/mcp/app", server.URL + "/mcp/app", session + "/mcp", session + "/mcp"}
				for i := range 20 {
					endpoints = append(endpoints, fmt.Sprintf("%s/mcp/app-%d", session, i))
				}
				for i, ep := range endpoints {
					want := ep
					if i == 0 {
						want = ""
					}
					if token, err := config.Auth.AppToken(t.Context(), ep); strings.TrimRight(token, "=") != want || err != nil {
						t.Fatalf("%s: token=%.40q error=%v", ep, token, err)
					}
				}
				var want []string
				for i, ep := range slices.Compact(endpoints[1:]) {
					want = append(want, fmt.Sprintf("refresh-%d|%s", i, ep))
				}
				if !slices.Equal(refreshes, want) {
					t.Fatalf("refreshes = %v, want %v", refreshes, want)
				}
			}
			down.Store(tc.down)
			if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, config); tc.down != (err != nil) {
				t.Fatalf("logout error = %v, want error %v", err, tc.down)
			}
			down.Store(false)
			if tc.bearer != "" {
				if !tc.down && !slices.Equal(revoked, []string{fmt.Sprintf("refresh-%d", len(refreshes))}) {
					t.Fatalf("revoked tokens = %v", revoked)
				}
				if err := executeCommand(t.Context(), []string{"app", "list"}, nil, nil, config); err == nil || !strings.Contains(err.Error(), server.URL) {
					t.Fatalf("signed-out command error = %v, want error naming %s", err, server.URL)
				}
			} else if err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, config); err != nil {
				t.Fatalf("anonymous command after logout failed: %v", err)
			}
		})
	}
}

func TestMachineCredentials(t *testing.T) {
	t.Parallel()
	cfg := func(s *httptest.Server) commandConfig {
		return commandConfig{Auth: ClientConfig{
			Env:        []string{"HOLON_ORIGIN=" + s.URL, "HOLON_CLIENT_ID=ci-deployer", "HOLON_CLIENT_SECRET=ci-secret"},
			HTTPClient: originClient(s), ConfigDir: t.TempDir(),
		}}
	}
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"valid", 200, `{"access_token":"machine-token","token_type":"Bearer"}`, false},
		{"invalid secret", 401, `{"error":"invalid_client","error_description":"ci-secret"}`, true},
		{"invalid token", 200, `{"access_token":"invalid token ci-secret","token_type":"Bearer"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := machineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
				if id, secret, _ := r.BasicAuth(); id != "ci-deployer" || secret != "ci-secret" || r.PostFormValue("client_assertion") != "" || r.PostFormValue("scope") != "" {
					t.Error("incorrect machine token request")
				}
				w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			called := false
			newControlFixtures(t, server.Config.Handler.(*http.ServeMux)).Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-token" {
					t.Error("machine token missing")
				}
				writeJSON(w, struct{}{})
			})
			config := cfg(server)
			config.Auth.Env = append(config.Auth.Env, "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1")
			var output strings.Builder
			err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, &output, &output, config)
			if (err != nil) != tc.wantErr || called == tc.wantErr || strings.Contains(fmt.Sprint(err)+output.String(), "ci-secret") || strings.Contains(output.String(), "machine-token") {
				t.Fatalf("error = %v, called = %t, output = %q", err, called, output.String())
			}
			if files, err := os.ReadDir(config.Auth.ConfigDir); err != nil || len(files) != 0 {
				t.Fatalf("machine authentication wrote local credentials: files=%v error=%v", files, err)
			}
		})
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.APIPathInfo {
			t.Errorf("unexpected request %s on anonymous installation", r.URL.Path)
		}
		writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
	}))
	defer server.Close()
	if err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, cfg(server)); err == nil {
		t.Fatal("machine authentication succeeded on anonymous installation")
	}
	if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, cfg(server)); err == nil {
		t.Fatal("machine logout succeeded")
	}
}

func TestCommandsSelectAnInstallation(t *testing.T) {
	project := map[string]string{manifestFileName: "origin: project.example\n" + alphaManifest, "other.yaml": "origin: https://other.example/\n" + alphaManifest}
	configDelete := []string{"config", "delete", "alpha", "REGION"}
	session, _ := protocol.SessionAudience("https://project.example", protocol.ModeDevelopment, "s1")
	const saved, none = `{"origin":"https://saved.example"}`, "none"
	for _, tc := range []struct {
		host, resource, saved, info, moved string
		files                              map[string]string
		args, env                          []string
	}{
		{args: configDelete, host: "saved.example", info: `{"installation":{"origin":"https://other.example","uid":"installation"},"oauth":null}`},
		{args: configDelete, host: "saved.example", moved: "https://moved.example/"},
		{files: project, args: configDelete, host: "project.example"},
		{files: project, args: []string{"deploy", "--file", "other.yaml"}, host: "other.example"},
		{files: project, args: configDelete, env: []string{"HOLON_ORIGIN=https://env.example/"}, host: "env.example"},
		{files: project, args: append(configDelete, "--origin", "flag.example"), env: []string{"HOLON_ORIGIN=env.example"}, host: "flag.example"},
		{files: project, resource: session + "/mcp", host: "project.example"},
		{files: project, args: configDelete, env: []string{"ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1"}, host: "project.example"},
		{files: project, args: configDelete, env: []string{"HOLON_CLIENT_ID=ci", "HOLON_CLIENT_SECRET=ci-secret"}},
		{files: project, args: configDelete, env: []string{"HOLON_ID_TOKEN=e30.e30.c2ln"}},
		{args: configDelete, env: []string{"HOLON_CLIENT_ID=ci-deployer"}},
		{args: configDelete, env: []string{"HOLON_CLIENT_ID=", "HOLON_CLIENT_SECRET="}},
		{files: map[string]string{manifestFileName: "origin: http://project.example\n" + alphaManifest}, args: configDelete},
		{args: append(configDelete, "--origin=")},
		{args: []string{"login", "http://acme.example"}},
		{args: []string{"login", "https://one.example", "--origin", "https://two.example"}},
		{args: configDelete, saved: `{"origin":"acme.example/console"}`},
		{args: configDelete, saved: `{`},
		{args: configDelete, saved: none},
		{args: configDelete, saved: `{"origin":""}`},
		{files: project, args: []string{"dev", "alpha", "missing"}},
		{files: project, args: []string{"dev", "--ttl", "24h"}},
		{files: project, args: []string{"dev", "--json"}},
		{files: project, args: []string{"dev", "--session", "cli-pr-42"}},
		{files: project, args: []string{"dev", "--detach", "--ttl", "0s"}},
		{files: project, args: []string{"dev", "--detach", "--ttl", "1.5s"}},
		{files: project, args: []string{"dev", "--detach", "--ttl", "192h"}},
		{files: project, args: []string{"dev", "--detach", "--session", ""}},
		{args: []string{"config", "set", "--env", "staging", "chat", "API_URL", "value"}},
		{args: []string{"config", "set", "--session", "production", "chat", "API_URL", "value"}},
		{args: []string{"config", "set", "chat", "not-valid", "value"}},
		{args: []string{"config", "set", "Chat", "API_URL", "value"}},
		{args: []string{"session", "delete", "production"}},
	} {
		t.Run(fmt.Sprint(tc.args, tc.env, tc.saved), func(t *testing.T) {
			t.Chdir(t.TempDir())
			testfiles.Write(t, ".", tc.files)
			var contacted string
			config := commandConfig{Auth: ClientConfig{
				Env: tc.env, ConfigDir: t.TempDir(),
				HTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != protocol.APIPathInfo {
						t.Errorf("unexpected request %s past installation info", r.URL.Path)
					}
					contacted = r.URL.Host
					rec := httptest.NewRecorder()
					switch {
					case tc.info != "":
						_, _ = io.WriteString(rec, tc.info)
					case tc.moved != "":
						http.Redirect(rec, r, tc.moved, http.StatusPermanentRedirect)
					default:
						return nil, errors.New("unreachable")
					}
					return rec.Result(), nil
				}),
			}}
			selection := cmp.Or(tc.saved, saved)
			if selection != none {
				testfiles.Write(t, config.Auth.ConfigDir, map[string]string{"config.json": selection})
			}
			var err error
			if tc.resource != "" {
				_, err = config.Auth.AppToken(t.Context(), tc.resource)
			} else {
				err = executeCommand(t.Context(), tc.args, nil, nil, config)
			}
			if contacted != tc.host || err == nil || tc.moved != "" && !strings.Contains(err.Error(), strings.TrimSuffix(tc.moved, "/")) {
				t.Fatalf("contacted %q, err %v; want %q", contacted, err, tc.host)
			}
			if selection != none && testfiles.Read(t, config.Auth.ConfigDir, "config.json") != selection {
				t.Fatal("a command other than a completed login changed the selection")
			}
		})
	}
}

func TestAppCommands(t *testing.T) {
	const official, acme = protocol.MCPRegistryOrigin, "https://registry.acme.example"
	const traceback = "Tool 'boom' raised an unexpected exception\nTraceback (most recent call last):\nRuntimeError: boom"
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
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"items": sessions}) })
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
			writeJSON(w, removed)
			return
		}
		for _, s := range append(sessions, production) {
			if s.Name == input.Session {
				writeJSON(w, s)
				return
			}
		}
		http.NotFound(w, r)
	})
	h.control.Handle([]string{protocol.ToolDeleteSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		updates = append(updates, "delete "+toolArgs(r)["session"].(string))
		writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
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
		resp, update := protocol.SessionResponse{Name: input.Session, Revision: "2"}, input.Session+" remove="+strings.Join(input.Remove, ",")
		for _, app := range input.Desired.Apps {
			if app["image"] == nil && app["remote"] == nil {
				t.Errorf("updated app without its image: %s", app)
			}
			if app["registries"] == nil {
				resp.Listings = []protocol.Listing{{App: "demo", Name: "com.example/demo", Version: "1.0.0", Registries: []string{official}}}
			}
			delete(app, "image")
			fields, _ := json.Marshal(app)
			update += " " + string(fields)
		}
		updates = append(updates, update)
		writeJSON(w, resp)
	})
	h.control.Handle([]string{protocol.ToolSetValue, protocol.ToolDeleteValue, protocol.ToolGetEgress, protocol.ToolSetEgress}, nil, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		updates = append(updates, strings.TrimSuffix(r.Host, h.baseHost)+" "+toolName(r)+" "+string(body))
		var input protocol.SetEgressRequest
		_ = json.Unmarshal(body, &input)
		writeJSON(w, protocol.EgressResponse{AppEgressPolicy: input.Policy, Revision: "1"})
	})
	h.control.Handle([]string{protocol.ToolGetLogs}, map[string]string{"session": "production"}, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.2Z", "app": "alpha", "body": traceback, "traceId": "aaaa"}}})
	})
	h.mux.HandleFunc("GET /sessions/s-three/logs", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "2026-11-09T10:00:00.1Z  hf s-three\n")
	})
	h.start(t)
	h.run.Clock = testingclock.NewFakeClock(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format("15:04:05")
	columnGap := regexp.MustCompile(` {2,}`)
	for _, tc := range []struct {
		args               []string
		stdin, hookFailure string
		updates, output    []string
		wantErr            bool
		errContains        []string
	}{
		{args: []string{"app", "list"}, output: []string{"s-one 8m chat https://s-one.example/chat/mcp image registry.example/chat@", "s-one 8m other - ", "s-two - chat", "s-two - draft - source", "s-three - hf - remote huggingface.co public huggingface.co:443", "s-empty 23h59m -\n"}},
		{args: []string{"access", "set", "chat", "oauth", "app:chat:read"}, updates: []string{`s-one remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]}}},"name":"chat"}`, `s-two remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]},"callers":["other"]}},"name":"chat"}`}, output: []string{"chat access in dev session s-one: ", "chat access in dev session s-two: "}},
		{args: []string{"app", "remove", "chat"}, updates: []string{"s-one remove=chat", "s-two remove=chat"}, output: []string{"Removed chat from dev session s-one.", "Removed chat from dev session s-two."}},
		{args: []string{"app", "remove", "chat", "--session", "s-two"}, hookFailure: "BackoffLimitExceeded", updates: []string{"s-two remove=chat"}, wantErr: true, errContains: []string{"pre-delete: BackoffLimitExceeded"}},
		{args: []string{"app", "get", "chat"}, output: []string{"# dev session s-one", "# dev session s-two"}},
		{args: []string{"access", "set", "chat", "public", "--callers", "finance,live"}, updates: []string{`s-one remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`, `s-two remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`}},
		{args: []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""}, updates: []string{`s-two remove= {"access":{"server":{"callers":[]}},"name":"chat"}`}},
		{args: []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"}, updates: []string{`s-two remove= {"access":{"server":{"oauth":{}}},"name":"chat"}`}},
		{args: []string{"app", "get", "missing"}, wantErr: true},
		{args: []string{"session", "delete", "s-one"}, updates: []string{"delete s-one"}},
		{args: []string{"session", "delete", "s-gone"}},
		{args: []string{"registries", "get", "weather"}, output: []string{"weather com.example/weather 1.2.0 " + official + "\n", "weather com.example/weather 1.2.0 " + acme + "\n"}},
		{args: []string{"registries", "get", "demo"}, output: []string{"demo - - -\n"}},
		{args: []string{"registries", "set", "demo", official, acme}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":["` + official + `","` + acme + `"]}`}},
		{args: []string{"registries", "set", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":[]}`}},
		{args: []string{"registries", "delete", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo"}`}, output: []string{"demo com.example/demo 1.0.0 " + official + "\n"}},
		{args: []string{"registries", "set", "demo", "http://registry.acme.example"}, wantErr: true},
		{args: []string{"deploy", "hosted=https://mcp.example/mcp", "fresh=https://mcp.example/mcp"}, updates: []string{`production remove= {"access":{"server":{"oauth":{}}},"name":"fresh","remote":{"url":"https://mcp.example/mcp"}} {"access":{"server":{"oauth":{"scopes":["app:hosted:read"]}}},"name":"hosted","registries":[],"remote":{"url":"https://mcp.example/mcp"}}`}},
		{args: []string{"access", "delete", "chat/send_message"}, wantErr: true},
		{
			args:    []string{"config", "set", "alpha", "API_URL", "https://example.test"},
			updates: []string{`dev. set_value {"apps":["alpha"],"kind":"config","variable":"API_URL","value":"https://example.test"}`},
			output:  []string{"config API_URL for alpha in development on"},
		},
		{
			args:    []string{"config", "delete", "alpha", "API_URL", "--env", "prod"},
			updates: []string{`admin. delete_value {"apps":["alpha"],"kind":"config","variable":"API_URL"}`},
			output:  []string{"config API_URL for alpha in production"},
		},
		{
			args:    []string{"egress", "set", "alpha", "api.example.com:443"},
			updates: []string{`admin. get_egress {"app":"alpha"}`, `admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[{"host":"api.example.com","ports":[443]}]}}`},
		},
		{
			args:    []string{"egress", "set", "alpha"},
			updates: []string{`admin. get_egress {"app":"alpha"}`, `admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[]}}`},
			output:  []string{"no egress"},
		},
		{
			args:    []string{"egress", "delete", "*"},
			updates: []string{`admin. get_egress {"app":"*"}`, `admin. set_egress {"app":"*","expectedRevision":"1","policy":{}}`},
			output:  []string{"none set"},
		},
		{
			args: []string{"secret", "set", "alpha", "API_KEY", "--session", "s-one"}, stdin: "piped-secret\n",
			updates: []string{`dev. set_value {"session":"s-one","apps":["alpha"],"kind":"secret","variable":"API_KEY","value":"piped-secret"}`},
			output:  []string{"secret API_KEY for alpha in dev session s-one"},
		},
		{args: []string{"secret", "set", "alpha", "API_KEY"}, stdin: "\n", wantErr: true},
		{args: []string{"secret", "set", "alpha", "API_KEY"}, stdin: "sensitive\n\n", wantErr: true},
		{args: []string{"logs", "alpha", "--env", "prod"}, output: []string{local + " alpha " + traceback + " trace_id=aaaa\n"}},
		{args: []string{"logs"}, wantErr: true, errContains: []string{"s-one", "s-two"}},
	} {
		updates, hookFailure = nil, tc.hookFailure
		var out bytes.Buffer
		var stdin io.Reader
		if tc.stdin != "" {
			stdin = strings.NewReader(tc.stdin)
		}
		err := executeCommandWithInput(t.Context(), tc.args, stdin, &out, nil, h.run)
		if (err != nil) != tc.wantErr || err != nil && strings.Contains(err.Error(), "sensitive") {
			t.Fatalf("holon %v: err=%v, want err=%t", tc.args, err, tc.wantErr)
		}
		for _, want := range tc.errContains {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("holon %v: err=%v, want %q", tc.args, err, want)
			}
		}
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
	ctx, cancel := context.WithCancel(t.Context())
	followed := &observedOutput{onWrite: func(string) { cancel() }}
	if err := executeCommand(ctx, []string{"logs", "hf", "-f"}, followed, nil, h.run); !errors.Is(err, context.Canceled) {
		t.Fatalf("follow = %v", err)
	}
	if want := local + "  hf s-three\n"; followed.String() != want {
		t.Fatalf("followed = %q, want %q", followed.String(), want)
	}
}

func TestServerJSONSchema(t *testing.T) {
	generated := must(ServerJSONSchema())(t)
	compiler := jsonschema.NewCompiler()
	ok(t, compiler.AddResource("server", must(jsonschema.UnmarshalJSON(bytes.NewReader(generated)))(t)))
	schema := must(compiler.Compile("server"))(t)
	for _, tc := range []struct {
		holon string
		valid bool
	}{
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0"}},"egress":[{"host":"{API_HOST}","ports":[443]}]`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0","mayAct":true}}`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders"}}`, false},
		{`"requires":{"orders":{"url":"https://orders.example/mcp"}}`, true},
		{`"requires":{"orders":{"mayAct":true}}`, true}, {`"requires":{"orders":{}}`, true},
		{`"requires":null`, true}, {`"requires":{},"egress":null`, false}, {`"requires":{},"unknown":true`, false},
		{`"requires":{},"reach":"person"`, true}, {`"requires":{},"reach":"everyone"`, false},
		{`"requires":{},"wellKnown":["oauth-protected-resource"]`, true}, {`"requires":{},"wellKnown":["oauth-protected-resource/mcp"]`, false},
	} {
		value := must(jsonschema.UnmarshalJSON(strings.NewReader(`{"name":"io.github.acme/app","version":"1.0.0","packages":[],"_meta":{"other.publisher":{"custom":true},` +
			`"io.modelcontextprotocol.registry/publisher-provided":{"other.extension":{},"sh.holon":{` + tc.holon + `}}}}`)))(t)
		if err := schema.Validate(value); (err == nil) != tc.valid {
			t.Errorf("%s: valid=%t: %v", tc.holon, tc.valid, err)
		}
	}
}

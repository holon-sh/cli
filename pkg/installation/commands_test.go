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
	"testing/synctest"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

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
			synctest.Test(t, func(t *testing.T) {
				h := newRunHarness(t)
				var revoked []string
				var down atomic.Bool
				rotates, validUntil := 0, map[string]time.Time{}
				if tc.bearer == "" {
					h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
						writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}})
					})
				} else {
					h.onAuth = func(r *http.Request) {
						if r.URL.Path == "/revoke" {
							revoked = append(revoked, r.FormValue("token"))
						}
					}
					h.onToken = func(w http.ResponseWriter, r *http.Request) {
						res, access, expires := r.FormValue("resource"), "access-secret", 120
						if res == "" {
							clear(validUntil)
						} else {
							if r.FormValue("refresh_token") != fmt.Sprintf("refresh-%d", rotates) || time.Until(validUntil[res]) > accessSafety {
								t.Errorf("unexpected refresh for %s with %q (want refresh-%d)", res, r.FormValue("refresh_token"), rotates)
							}
							rotates++
							if res != adminAudience(testOrigin) {
								access, expires = res+strings.Repeat("=", 4<<10), 3600
							}
							validUntil[res] = time.Now().Add(time.Duration(expires) * time.Second)
						}
						writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": access, "refresh_token": fmt.Sprintf("refresh-%d", rotates), "expires_in": expires})
					}
				}
				var deletions atomic.Int32
				h.control.on(func(w http.ResponseWriter, r *http.Request) {
					deletions.Add(1)
					if got := r.Header.Get(protocol.HeaderAuthorization); got != tc.bearer {
						t.Errorf("authorization = %q, want %q", got, tc.bearer)
					}
					writeJSON(w, struct{}{})
				}, protocol.ToolDeleteValue)
				h.control.on(func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"identity": map[string]any{"profile": map[string]any{"email": "dev@example.com"}}})
				}, protocol.ToolGetIdentity)
				base := httptest.NewTestServer(t, h.mux).Client()
				config := commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir(), HTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
					if down.Load() {
						return nil, errors.New("unreachable")
					}
					return base.Transport.RoundTrip(r)
				})}}
				deleteCmd := []string{"config", "delete", "chat", "REGION", "--env", "prod"}
				var output, progress strings.Builder
				for _, args := range [][]string{{"login", testOrigin}, {"login"}, deleteCmd} {
					ok(t, executeCommand(t.Context(), args, &output, &progress, config))
				}
				if tc.bearer != "" && (!strings.Contains(progress.String(), "ABCD-EFGH") || !strings.Contains(progress.String(), "dev@example.com")) {
					t.Fatalf("login progress: %q", progress.String())
				}
				for _, secret := range []string{"access-secret", "device-secret", "refresh-0", fmt.Sprintf("refresh-%d", rotates)} {
					if strings.Contains(output.String()+progress.String(), secret) {
						t.Fatal("login exposed a credential")
					}
				}
				if tc.bearer != "" && !tc.down {
					session := must(protocol.SessionAudience(testOrigin, protocol.ModeDevelopment, "calm-fox-42"))(t)
					control := must(protocol.HostOrigin(testOrigin, protocol.DevHost, ""))(t)
					checkApp := func(ep, want string) {
						t.Helper()
						if tok := must(config.Auth.AppToken(t.Context(), ep))(t); strings.TrimRight(tok, "=") != want {
							t.Fatalf("%s: token=%.40q, want %q", ep, tok, want)
						}
					}
					checkApp("https://example.com/mcp/app", "")
					for _, ep := range []string{testOrigin + "/mcp/app", session + "/mcp", control + "/mcp", session + "/mcp", control + "/mcp", testOrigin + "/mcp/app"} {
						checkApp(ep, ep)
					}
					for i := range 20 {
						ep := fmt.Sprintf("%s/mcp/app-%02d", session, i)
						checkApp(ep, ep)
					}
					time.Sleep(100 * time.Second)
					ok(t, executeCommand(t.Context(), deleteCmd, nil, nil, config))
					checkApp(session+"/mcp/app-19", session+"/mcp/app-19")
					ok(t, executeCommand(t.Context(), deleteCmd, nil, nil, config))
				}
				down.Store(tc.down)
				if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, config); tc.down != (err != nil) {
					t.Fatalf("logout error = %v, want error %v", err, tc.down)
				}
				down.Store(false)
				if tc.bearer != "" && !tc.down && !slices.Equal(revoked, []string{fmt.Sprintf("refresh-%d", rotates)}) {
					t.Fatalf("revoked tokens = %v", revoked)
				}
				deletions.Store(0)
				if err := executeCommand(t.Context(), deleteCmd, nil, nil, config); (err != nil) != (tc.bearer != "") || (deletions.Load() == 1) != (tc.bearer == "") {
					t.Fatalf("post-logout command: err=%v, deletions=%d", err, deletions.Load())
				}
				time.Sleep(defaultHTTPTimeout)
			})
		})
	}
}

func TestMachineCredentials(t *testing.T) {
	t.Setenv("HOLON_CLIENT_ID", "ci-deployer")
	t.Setenv("HOLON_CLIENT_SECRET", "ci-secret")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://github.example/token?v=1")
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"valid", 200, `{"access_token":"machine-token","token_type":"Bearer"}`, false},
		{"invalid secret", 401, `{"error":"invalid_client","error_description":"ci-secret"}`, true},
		{"invalid token", 200, `{"access_token":"invalid token ci-secret","token_type":"Bearer"}`, true},
		{"anonymous", 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mux := http.NewServeMux()
				mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
					assertOrigin(t, r, "dev."+testHost)
					info := protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}, Version: "test"}
					if tc.status != 0 {
						info.OAuth = &protocol.OAuthInfo{Issuer: "https://identity.example/realm", AdminAudience: adminAudience(testOrigin), CLIClientID: "human-cli"}
					}
					writeJSON(w, info)
				})
				mux.HandleFunc("/realm/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
					assertOrigin(t, r, "identity.example")
					writeJSON(w, map[string]any{"issuer": "https://identity.example/realm", "token_endpoint": "https://identity.example/token"})
				})
				mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
					assertOrigin(t, r, "identity.example")
					if id, secret, _ := r.BasicAuth(); id != "ci-deployer" || secret != "ci-secret" || r.PostFormValue("client_assertion") != "" || r.PostFormValue("scope") != "" {
						t.Error("incorrect machine token request")
					}
					w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				})
				called := false
				newControlFixtures(t, mux).on(func(w http.ResponseWriter, r *http.Request) {
					called = true
					if r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-token" {
						t.Error("machine token missing")
					}
					writeJSON(w, struct{}{})
				}, protocol.ToolDeleteValue)
				config := commandConfig{Auth: ClientConfig{Origin: testOrigin, HTTPClient: httptest.NewTestServer(t, mux).Client(), ConfigDir: t.TempDir()}}
				var output strings.Builder
				err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, &output, &output, config)
				if (err != nil) != tc.wantErr || called == tc.wantErr || strings.Contains(fmt.Sprint(err)+output.String(), "ci-secret") || strings.Contains(output.String(), "machine-token") {
					t.Fatalf("error = %v, called = %t, output = %q", err, called, output.String())
				}
				if executeCommand(t.Context(), []string{"logout"}, nil, nil, config) == nil {
					t.Fatal("machine logout succeeded")
				}
				if files, err := os.ReadDir(config.Auth.ConfigDir); err != nil || len(files) != 0 {
					t.Fatalf("machine authentication wrote local credentials: files=%v error=%v", files, err)
				}
			})
		})
	}
}

func TestCommandsSelectAnInstallation(t *testing.T) {
	project := map[string]string{manifestFileName: "origin: project.example\n" + alphaManifest, "other.yaml": "origin: https://other.example/\n" + alphaManifest}
	configDelete := []string{"config", "delete", "alpha", "REGION"}
	session, _ := protocol.SessionAudience("https://project.example", protocol.ModeDevelopment, "s1")
	const saved, none = `{"origin":"https://saved.example"}`, "none"
	for _, tc := range []struct {
		host, resource, contract, saved, info, moved string
		files                                        map[string]string
		args                                         []string
		env                                          map[string]string
	}{
		{args: configDelete, host: "dev.saved.example", info: `{"installation":{"origin":"https://other.example","uid":"installation"},"oauth":null}`},
		{args: configDelete, host: "saved.example", moved: "https://moved.example/"},
		{files: project, args: configDelete, host: "dev.project.example"},
		{files: project, args: []string{"deploy", "--file", "other.yaml"}, host: "dev.other.example"},
		{files: project, args: configDelete, env: map[string]string{"HOLON_ORIGIN": "https://env.example/"}, host: "dev.env.example"},
		{files: project, args: append(configDelete, "--origin", "flag.example"), env: map[string]string{"HOLON_ORIGIN": "env.example"}, host: "dev.flag.example"},
		{files: project, resource: session + "/mcp", host: "project.example"},
		{files: project, resource: "https://dev.project.example/mcp", host: "dev.project.example"},
		{contract: "alpha", host: "admin.saved.example"},
		{files: project, args: configDelete, env: map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": "https://github.example/token?v=1"}, host: "dev.project.example"},
		{files: project, args: configDelete, env: map[string]string{"HOLON_CLIENT_ID": "ci", "HOLON_CLIENT_SECRET": "ci-secret"}},
		{files: project, args: configDelete, env: map[string]string{"HOLON_ID_TOKEN": "e30.e30.c2ln"}},
		{args: configDelete, env: map[string]string{"HOLON_CLIENT_ID": "ci-deployer"}},
		{args: configDelete, env: map[string]string{"HOLON_CLIENT_ID": "", "HOLON_CLIENT_SECRET": ""}},
		{files: map[string]string{manifestFileName: "origin: http://project.example\n" + alphaManifest}, args: configDelete},
		{args: append(configDelete, "--origin=")},
		{args: []string{"login", "https://one.example", "--origin", "https://two.example"}},
		{args: configDelete, saved: `{"origin":"acme.example/console"}`},
		{args: configDelete, saved: `{`},
		{args: configDelete, saved: none},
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
			synctest.Test(t, func(t *testing.T) {
				t.Chdir(t.TempDir())
				testfiles.Write(t, ".", tc.files)
				for name, value := range tc.env {
					t.Setenv(name, value)
				}
				var contacted string
				config := commandConfig{Auth: ClientConfig{
					ConfigDir: t.TempDir(),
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
							if strings.HasPrefix(r.URL.Host, "dev.") {
								http.NotFound(rec, r)
							} else {
								http.Redirect(rec, r, tc.moved, http.StatusPermanentRedirect)
							}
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
				switch {
				case tc.resource != "":
					_, err = config.Auth.AppToken(t.Context(), tc.resource)
				case tc.contract != "":
					lookup, closeClient := config.Auth.AppContracts("")
					defer closeClient()
					_, err = lookup(t.Context(), tc.contract)
				default:
					err = executeCommand(t.Context(), tc.args, nil, nil, config)
				}
				if contacted != tc.host || err == nil || tc.moved != "" && !strings.Contains(err.Error(), strings.TrimSuffix(tc.moved, "/")) {
					t.Fatalf("contacted %q, err %v; want %q", contacted, err, tc.host)
				}
				if selection != none && testfiles.Read(t, config.Auth.ConfigDir, "config.json") != selection {
					t.Fatal("a command other than a completed login changed the selection")
				}
			})
		})
	}
}

func TestAppCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
			{Name: "s-one", Revision: "1", Apps: []protocol.App{app("chat"), app("other")}, Endpoints: []protocol.SessionEndpoint{{Name: "chat", URL: "https://s-one.example/chat/mcp"}}},
			{Name: "s-two", Revision: "1", Apps: []protocol.App{called, {Name: "draft", Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}, {Name: "hf", Inherited: true, Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
			{Name: "s-three", Revision: "1", Apps: []protocol.App{app("other"), {Name: "hf", Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}, {Name: "storage", Remote: &protocol.Remote{URL: "https://{ACCOUNT}.blob.example/path?x=1"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
			{Name: "s-empty", Revision: "1", Apps: []protocol.App{}},
		}
		demo, hosted, db := app("demo"), app("hosted"), app("db")
		demo.Release, demo.Registries = &protocol.Release{Name: "com.example/demo", Version: "1.0.0"}, []string{acme}
		hosted.Access.Server.OAuth, hosted.Registries = &protocol.OAuthRequirement{Scopes: []string{"app:hosted:read"}}, []string{}
		db.Binding = true
		db.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}}
		production := protocol.SessionResponse{
			Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{app("weather"), demo, hosted, db},
			Listings: []protocol.Listing{{App: "weather", Name: "com.example/weather", Version: "1.2.0", Registries: []string{official, acme}}},
		}
		h := newRunHarness(t)
		var updates []string
		var hookFailure string
		const exited = "chat exited with code 139 in session s-one 2 minutes ago."
		died := sessionCompute{Apps: []appCompute{{App: "chat", Notices: []notice{
			{Reason: "exit", LastAt: time.Now().Add(-2 * time.Minute).Format(time.RFC3339), Message: exited, Output: "Error: boom\n    at main (/app/index.js:5:11)"},
		}}}}
		h.control.on(func(w http.ResponseWriter, _ *http.Request) {
			items := []any{sessionAnswer{sessions[0], died}}
			for _, s := range sessions[1:] {
				items = append(items, s)
			}
			writeJSON(w, map[string]any{"items": items})
		}, protocol.ToolListSessions)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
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
				writeJSON(w, sessionAnswer{removed, died})
				return
			}
			for _, s := range append(sessions, production) {
				if s.Name == input.Session {
					writeJSON(w, s)
					return
				}
			}
			http.NotFound(w, r)
		}, protocol.ToolGetSession)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			updates = append(updates, "delete "+toolArgs(r)["session"].(string))
			writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
		}, protocol.ToolDeleteSession)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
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
		}, protocol.ToolUpdateSession)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			updates = append(updates, strings.TrimSuffix(r.Host, testHost)+" "+toolName(r)+" "+string(body))
			var input protocol.SetEgressRequest
			_ = json.Unmarshal(body, &input)
			writeJSON(w, protocol.EgressResponse{AppEgressPolicy: input.Policy, Revision: "1"})
		}, protocol.ToolSetValue, protocol.ToolDeleteValue, protocol.ToolGetEgress, protocol.ToolSetEgress)
		h.control.onMatch(map[string]string{"session": "production"}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.2Z", "app": "alpha", "body": traceback, "traceId": "aaaa"}}})
		}, protocol.ToolGetLogs)
		h.control.onMatch(map[string]string{"session": "s-three"}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.1Z", "app": "hf", "body": "s-three"}}})
		}, protocol.ToolGetLogs)
		h.start(t)
		now := time.Now().UTC()
		sessions[0].ExpiresAt = now.Add(8*time.Minute + 20*time.Second).Format(time.RFC3339)
		sessions[3].ExpiresAt = now.Add(23*time.Hour + 59*time.Minute).Format(time.RFC3339)
		local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format("15:04:05")
		columnGap := regexp.MustCompile(` {2,}`)
		for _, tc := range []struct {
			args               []string
			stdin, hookFailure string
			updates, output    []string
			wantErr            bool
			errContains        []string
		}{
			{args: []string{"app", "list"}, output: []string{"s-one 8m chat https://s-one.example/chat/mcp image registry.example/chat@", "s-one 8m other - ", "s-two - chat", "s-two - draft - source", "s-three - hf - remote huggingface.co public huggingface.co:443", "s-three - storage - remote {ACCOUNT}.blob.example public {ACCOUNT}.blob.example:443", "s-empty 23h59m -\n\n" + exited + "\n Error: boom\n at main (/app/index.js:5:11)\n"}},
			{args: []string{"access", "set", "chat", "oauth", "app:chat:read"}, updates: []string{`s-one remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]}}},"name":"chat"}`, `s-two remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]},"callers":["other"]}},"name":"chat"}`}},
			{args: []string{"app", "remove", "chat"}, updates: []string{"s-one remove=chat", "s-two remove=chat"}},
			{args: []string{"app", "remove", "chat", "--session", "s-two"}, hookFailure: "BackoffLimitExceeded", updates: []string{"s-two remove=chat"}, wantErr: true, errContains: []string{"pre-delete: BackoffLimitExceeded"}},
			{args: []string{"app", "get", "chat"}, output: []string{"# dev session s-one", "notices:\n - |-\n " + exited + "\n Error: boom\n at main (/app/index.js:5:11)\n", "# dev session s-two"}},
			{args: []string{"access", "set", "chat", "public", "--callers", "finance,live"}, updates: []string{`s-one remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`, `s-two remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`}},
			{args: []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""}, updates: []string{`s-two remove= {"access":{"server":{"callers":[]}},"name":"chat"}`}},
			{args: []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"}, updates: []string{`s-two remove= {"access":{"server":{"oauth":{}}},"name":"chat"}`}},
			{args: []string{"access", "set", "db", "public", "--env", "prod"}, wantErr: true, errContains: []string{"db is a binding and admits only the platform controller"}},
			{args: []string{"access", "delete", "db/bind", "--env", "prod"}, wantErr: true, errContains: []string{"db is a binding and admits only the platform controller"}},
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
			{
				args:    []string{"config", "set", "alpha", "API_URL", "https://example.test"},
				updates: []string{`dev. set_value {"apps":["alpha"],"kind":"config","variable":"API_URL","value":"https://example.test"}`},
			},
			{
				args:    []string{"config", "delete", "alpha", "API_URL", "--env", "prod"},
				updates: []string{`admin. delete_value {"apps":["alpha"],"kind":"config","variable":"API_URL"}`},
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
			},
			{args: []string{"secret", "set", "alpha", "API_KEY"}, stdin: "\n", wantErr: true},
			{args: []string{"secret", "set", "alpha", "API_KEY"}, stdin: "sensitive\n\n", wantErr: true},
			{args: []string{"logs", "alpha", "--env", "prod"}, output: []string{local + " alpha " + traceback + " trace_id=aaaa\n"}},
			{args: []string{"logs"}, wantErr: true, errContains: []string{"s-one", "s-two"}},
		} {
			updates, hookFailure = nil, tc.hookFailure
			var out bytes.Buffer
			err := executeCommandWithInput(t.Context(), tc.args, strings.NewReader(tc.stdin), &out, nil, h.run)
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
	})
}

func TestServerJSONSchema(t *testing.T) {
	generated := must(ServerJSONSchema())(t)
	var schema jsonschema.Schema
	ok(t, json.Unmarshal(generated, &schema))
	resolved := must(schema.Resolve(nil))(t)
	ok(t, resolved.Validate(map[string]any{"name": "io.github.acme/app", "version": "1.0.0"}))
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
		{`"requires":{},"bindings":["postgres"]`, true}, {`"requires":{},"bindings":["Bad_Name"]`, false},
		{`"requires":{},"bindings":["db","db"]`, false}, {`"binding":true`, true}, {`"binding":"yes"`, false},
	} {
		var value any
		ok(t, json.Unmarshal([]byte(`{"name":"io.github.acme/app","version":"1.0.0","packages":[],"_meta":{"other.publisher":{"custom":true},`+
			`"io.modelcontextprotocol.registry/publisher-provided":{"other.extension":{},"sh.holon":{`+tc.holon+`}}}}`), &value))
		if err := resolved.Validate(value); (err == nil) != tc.valid {
			t.Errorf("%s: valid=%t: %v", tc.holon, tc.valid, err)
		}
	}
	var projSchema jsonschema.Schema
	ok(t, json.Unmarshal(must(ProjectJSONSchema())(t), &projSchema))
	projResolved := must(projSchema.Resolve(nil))(t)
	for _, tc := range []struct {
		doc   string
		valid bool
	}{
		{`{"origin":"acme.holon.tools","apps":[{"name":"api","path":"./api"}]}`, true},
		{`{"origin":"acme.holon.tools"}`, true},
		{`{"apps":[{"path":"./api"}]}`, false},
		{`{"apps":null}`, false},
		{`{"apps":[{"name":"api","unknown":true}]}`, false},
		{`{"unknown":true}`, false},
	} {
		var value any
		ok(t, json.Unmarshal([]byte(tc.doc), &value))
		if err := projResolved.Validate(value); (err == nil) != tc.valid {
			t.Errorf("project %s: valid=%t: %v", tc.doc, tc.valid, err)
		}
	}
}

func TestRemoteHost(t *testing.T) {
	for _, tc := range []struct {
		raw, host, egress string
	}{
		{"https://huggingface.co/mcp", "huggingface.co", "huggingface.co:443"},
		{"https://{ACCOUNT}.blob.example/path?x=1", "{ACCOUNT}.blob.example", "{ACCOUNT}.blob.example:443"},
		{"https://{ACCOUNT}.blob.example:8443/path?x=1#frag", "{ACCOUNT}.blob.example:8443", "{ACCOUNT}.blob.example:8443"},
		{"https://{ACCOUNT}.example:{PORT}/mcp", "{ACCOUNT}.example:{PORT}", "{ACCOUNT}.example:{PORT}"},
		{"{BASE_URL}/mcp?next=https://other.example", "{BASE_URL}", "{BASE_URL}:443"},
		{"https://user:pass@{ACCOUNT}.example/mcp", "{ACCOUNT}.example", "{ACCOUNT}.example:443"},
		{"https://[::1]/mcp", "[::1]", "[::1]:443"},
		{"https://[::1]:8443/mcp", "[::1]:8443", "[::1]:8443"},
		{"https://api.example:/mcp", "api.example:", "api.example:443"},
		{"https://:/mcp", ":", ""},
		{"", "", ""},
	} {
		remote := protocol.Remote{URL: tc.raw}
		if got := remoteHost(remote); got != tc.host {
			t.Errorf("remoteHost(%q) = %q, want %q", tc.raw, got, tc.host)
		}
		if got := egressSummary(protocol.App{Remote: &remote}); got != tc.egress {
			t.Errorf("egressSummary(%q) = %q, want %q", tc.raw, got, tc.egress)
		}
	}
}

func TestMemory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var set []any
		h := newRunHarness(t)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			assertOrigin(t, r, "dev."+testHost)
			set = append(set, toolArgs(r)["app"], toolArgs(r)["memory"])
			writeJSON(w, struct{}{})
		}, "set_app_memory")
		h.control.on(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"items": []protocol.SessionResponse{{Name: "dev-one", Apps: []protocol.App{{Name: "chat"}}}}})
		}, protocol.ToolListSessions)
		h.start(t)
		for _, tc := range []struct {
			args, out, err string
			set            []any
		}{
			{args: "set chat 1GiB", set: []any{"chat", "1Gi"}, out: "chat has 1GiB memory in every development session"},
			{args: "delete gone", set: []any{"gone", nil}, out: "gone has default memory"},
			{args: "set chat B", err: "the memory is empty"},
			{args: "set chta 1GiB", err: "app chta is not in any development session"},
			{args: "set chat 3GiB --env prod", err: "--set apps.memory.chat=2Gi"},
		} {
			set = nil
			var out bytes.Buffer
			err := executeCommand(t.Context(), append([]string{"memory"}, strings.Fields(tc.args)...), &out, nil, h.run)
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("memory %s: err = %v, want %q", tc.args, err, tc.err)
			}
			if !slices.Equal(set, tc.set) || !strings.Contains(out.String(), tc.out) {
				t.Errorf("memory %s: set %v, out %q", tc.args, set, out.String())
			}
		}
	})
}

func TestControlCall(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var status int
		var body, contentType, wantTool string
		var requests int
		mux := http.NewServeMux()
		mountDeviceAuth(t, mux, testOrigin, func(*http.Request) {}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "bearer-secret", "refresh_token": "refresh-secret", "expires_in": 3600})
		})
		mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
			requests++
			raw, _ := io.ReadAll(r.Body)
			msg, err := jsonrpc.DecodeMessage(raw)
			if err != nil {
				t.Errorf("decode MCP request: %v", err)
			} else if parsed, issue := bridgeproxy.ParseRequest(r.Header, msg, bridgeproxy.CurrentVersion); issue != nil || parsed.Message.Method != bridgeproxy.MethodCallTool || parsed.Name != wantTool {
				t.Errorf("unexpected MCP request: method=%v name=%q want=%q issue=%v", msg, parsed.Name, wantTool, issue)
			}
			if r.Header.Get(protocol.HeaderInstallationUID) != "test-installation" || r.Header.Get(protocol.HeaderAuthorization) != "Bearer bearer-secret" {
				t.Errorf("missing auth or installation header: uid=%q auth=%q", r.Header.Get(protocol.HeaderInstallationUID), r.Header.Get(protocol.HeaderAuthorization))
			}
			w.Header().Set(protocol.HeaderContentType, cmp.Or(contentType, protocol.MIMEApplicationJSON))
			w.WriteHeader(cmp.Or(status, http.StatusOK))
			_, _ = io.WriteString(w, body)
		})
		config := commandConfig{Auth: ClientConfig{Origin: testOrigin, ConfigDir: t.TempDir(), HTTPClient: httptest.NewTestServer(t, mux).Client()}}
		wantTool, body = protocol.ToolGetIdentity, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{}}}`
		ok(t, executeCommand(t.Context(), []string{"login"}, nil, nil, config))
		client := must(NewClient(t.Context(), config.Auth))(t)
		defer client.Close()
		wantTool = protocol.ToolGetSession

		for _, tc := range []struct {
			name        string
			status      int
			contentType string
			body        string
			wantName    string
			wantStatus  int
			wantErr     error
			wantRPC     int64
		}{
			{name: "direct tool call", body: `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"name":"dev-one"}}}`, wantName: "dev-one"},
			{
				name: "sse tool call", contentType: "text/event-stream; charset=utf-8", wantName: "dev-sse",
				body: ": keepalive\n\nid: 0\ndata:\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\nevent: custom\ndata: ignored\n\ndata: {\"jsonrpc\":\"2.0\",\ndata: \"id\":1,\"result\":{\"structuredContent\":{\"name\":\"dev-sse\"}}}\n\n",
			},
			{name: "sse without response", contentType: "text/event-stream", body: "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n", wantErr: errMalformedResponse},
			{name: "unsupported content type", contentType: "text/plain", body: `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"name":"dev-one"}}}`, wantErr: errMalformedResponse},
			{name: "tool error", body: `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"structuredContent":{"error":{"code":"not_found","message":"missing"}}}}`, wantStatus: http.StatusNotFound},
			{name: "jsonrpc error", body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"bad params"}}`, wantRPC: jsonrpc.CodeInvalidParams},
			{name: "jsonrpc error with bearer token", body: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"rejected bearer-secret"}}`, wantErr: errMalformedResponse},
			{name: "wrong response id", body: `{"jsonrpc":"2.0","id":2,"result":{"structuredContent":{"name":"dev-one"}}}`, wantErr: errMalformedResponse},
			{name: "null structured content", body: `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":null}}`, wantErr: errMalformedResponse},
			{name: "invalid json", body: `{`, wantErr: errMalformedResponse},
			{name: "http error", status: http.StatusServiceUnavailable, body: `{"error":{"code":"unavailable","message":"busy"}}`, wantStatus: http.StatusServiceUnavailable},
		} {
			status, contentType, body, requests = tc.status, tc.contentType, tc.body, 0
			var out protocol.SessionResponse
			err := client.Call(t.Context(), protocol.DevHost, protocol.ToolGetSession, protocol.GetSessionRequest{Session: "dev-one"}, &out)
			if requests != 1 {
				t.Fatalf("%s: MCP requests = %d, want 1", tc.name, requests)
			}
			if strings.Contains(fmt.Sprint(err), "bearer-secret") {
				t.Fatalf("%s: error leaked bearer token: %v", tc.name, err)
			}
			switch {
			case tc.wantName != "":
				if err != nil || out.Name != tc.wantName {
					t.Fatalf("%s: out = %+v, err = %v", tc.name, out, err)
				}
			case tc.wantStatus != 0:
				if HTTPStatus(err) != tc.wantStatus {
					t.Fatalf("%s: HTTPStatus(%v) = %d, want %d", tc.name, err, HTTPStatus(err), tc.wantStatus)
				}
			case tc.wantRPC != 0:
				if wire, ok := errors.AsType[*jsonrpc.Error](err); !ok || wire.Code != tc.wantRPC {
					t.Fatalf("%s: err = %v, want jsonrpc code %d", tc.name, err, tc.wantRPC)
				}
			case !errors.Is(err, tc.wantErr):
				t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.wantErr)
			}
		}
	})
}

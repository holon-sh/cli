package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/oauth2"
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
			var revoked []string
			if tc.bearer == "" {
				mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
				})
			} else {
				mountDeviceAuth(t, mux, func() string { return server.URL + "/" }, func(r *http.Request) {
					if r.URL.Path == "/revoke" {
						revoked = append(revoked, r.FormValue("token"))
					}
				}, 120, 1, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-secret", "refresh_token": "refresh-one", "expires_in": 120})
				})
			}
			control := newControlFixtures(t, mux)
			control.Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(protocol.HeaderAuthorization); got != tc.bearer {
					t.Errorf("authorization = %q, want %q", got, tc.bearer)
				}
				writeJSON(w, struct{}{})
			})
			control.Handle([]string{"get_identity"}, nil, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, map[string]any{"identity": map[string]any{
					"issuer": "https://identity.example", "subject": "user-1", "scopes": []string{},
					"profile": map[string]any{"name": "Dev", "email": "dev@example.com"},
				}})
			})
			server = httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)
			config := commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir(), HTTPClient: originClient(server)}}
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
			for _, secret := range []string{"access-secret", "device-secret", "refresh-one"} {
				if strings.Contains(output.String()+progress.String(), secret) {
					t.Fatal("login exposed a credential")
				}
			}
			regularFiles := func() (found []string) {
				_ = filepath.WalkDir(config.Auth.ConfigDir, func(p string, e fs.DirEntry, err error) error {
					if err == nil && !e.IsDir() && !strings.HasSuffix(p, ".lock") {
						rel, _ := filepath.Rel(config.Auth.ConfigDir, p)
						found = append(found, rel)
					}
					return nil
				})
				return found
			}
			if tc.bearer == "" && len(regularFiles()) != 1 || tc.bearer != "" && len(regularFiles()) != 2 {
				t.Fatalf("stored files = %v", regularFiles())
			}
			if tc.down {
				server.Close()
			}
			if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, config); tc.down != (err != nil) {
				t.Fatalf("logout error = %v, want error %v", err, tc.down)
			}
			if files := regularFiles(); len(files) != 1 {
				t.Fatalf("logout retained credentials: %v", files)
			}
			if tc.bearer != "" && !tc.down {
				if !slices.Equal(revoked, []string{"refresh-one"}) {
					t.Fatalf("revoked tokens = %v", revoked)
				}
				if err, want := executeCommand(t.Context(), []string{"app", "list"}, nil, nil, config), "not signed in; run holon login "+server.URL; err == nil || err.Error() != want {
					t.Fatalf("signed-out command error = %v, want %q", err, want)
				}
			}
			if got, want := testfiles.Read(t, config.Auth.ConfigDir, "config.json"), fmt.Sprintf(`{"origin":%q}`, server.URL); got != want {
				t.Fatalf("saved client configuration = %s; want %s", got, want)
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
		writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
	}))
	defer server.Close()
	if err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, cfg(server)); err == nil || !strings.Contains(err.Error(), "requires an identity-enabled installation") {
		t.Fatalf("machine authentication on anonymous installation: %v", err)
	}
	if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, cfg(server)); err == nil {
		t.Fatalf("machine logout = %v", err)
	}
}

func TestCommandsSelectAnInstallation(t *testing.T) {
	project := map[string]string{manifestFileName: "origin: project.example\n" + alphaManifest, "other.yaml": "origin: https://other.example/\n" + alphaManifest}
	configDelete := []string{"config", "delete", "alpha", "REGION"}
	session, _ := protocol.SessionAudience("https://project.example", protocol.ModeDevelopment, "s1")
	const saved, none = `{"origin":"https://saved.example"}`, "none"
	for _, tc := range []struct {
		host, err, resource, saved, info, moved string
		files                                   map[string]string
		args, env                               []string
	}{
		{args: configDelete, host: "saved.example", info: `{"installation":{"origin":"https://other.example","uid":"installation"},"oauth":null}`, err: "malformed response"},
		{args: configDelete, host: "saved.example", moved: "https://moved.example/", err: "this installation moved to https://moved.example; run holon login https://moved.example"},
		{files: project, args: configDelete, host: "project.example"},
		{files: project, args: []string{"deploy", "--file", "other.yaml"}, host: "other.example"},
		{files: project, args: configDelete, env: []string{"HOLON_ORIGIN=https://env.example/"}, host: "env.example"},
		{files: project, args: append(configDelete, "--origin", "flag.example"), env: []string{"HOLON_ORIGIN=env.example"}, host: "flag.example"},
		{files: project, resource: session + "/mcp", host: "project.example"},
		{files: project, args: configDelete, env: []string{"ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1"}, host: "project.example"},
		{files: project, args: configDelete, env: []string{"HOLON_CLIENT_ID=ci", "HOLON_CLIENT_SECRET=ci-secret"}, err: "set HOLON_ORIGIN"},
		{files: project, args: configDelete, env: []string{"HOLON_ID_TOKEN=e30.e30.c2ln"}, err: "set HOLON_ORIGIN"},
		{args: configDelete, env: []string{"HOLON_CLIENT_ID=ci-deployer"}, err: "requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together"},
		{args: configDelete, env: []string{"HOLON_CLIENT_ID=", "HOLON_CLIENT_SECRET="}, err: "requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together"},
		{files: map[string]string{manifestFileName: "origin: http://project.example\n" + alphaManifest}, args: configDelete, err: `holon.yaml: origin "http://project.example" is invalid`},
		{args: append(configDelete, "--origin="), err: `origin "" is invalid`},
		{args: []string{"login", "http://acme.example"}, err: `origin "http://acme.example" is invalid: expected HOST[:PORT] or https://HOST[:PORT]`},
		{args: []string{"login", "https://one.example", "--origin", "https://two.example"}, err: "cannot be combined"},
		{args: configDelete, saved: `{"origin":"acme.example/console"}`, err: `origin "acme.example/console" is invalid`},
		{args: configDelete, saved: `{`, err: "read Holon configuration"},
		{args: configDelete, saved: none, err: "no Holon installation selected"},
		{args: configDelete, saved: `{"origin":""}`, err: "no Holon installation selected"},
		{files: project, args: []string{"dev", "alpha", "missing"}, err: `unknown app "missing"`},
		{files: project, args: []string{"dev", "--ttl", "24h"}, err: "--ttl requires --detach"},
		{files: project, args: []string{"dev", "--json"}, err: "--json requires --detach"},
		{files: project, args: []string{"dev", "--session", "cli-pr-42"}, err: "--session requires --detach"},
		{files: project, args: []string{"dev", "--detach", "--ttl", "0s"}, err: "whole seconds"},
		{files: project, args: []string{"dev", "--detach", "--ttl", "1.5s"}, err: "whole seconds"},
		{files: project, args: []string{"dev", "--detach", "--ttl", "192h"}, err: "whole seconds"},
		{files: project, args: []string{"dev", "--detach", "--session", ""}, err: `invalid session name ""`},
		{args: []string{"config", "set", "--env", "staging", "chat", "API_URL", "value"}, err: "--env must be dev or prod"},
		{args: []string{"config", "set", "--session", "production", "chat", "API_URL", "value"}, err: "--session requires a development session"},
		{args: []string{"config", "set", "chat", "not-valid", "value"}, err: `invalid variable name "not-valid"`},
		{args: []string{"config", "set", "Chat", "API_URL", "value"}, err: `invalid app name "Chat"`},
		{args: []string{"session", "delete", "production"}, err: `invalid session name "production"`},
	} {
		t.Run(fmt.Sprint(tc.args, tc.env, tc.saved), func(t *testing.T) {
			t.Chdir(t.TempDir())
			testfiles.Write(t, ".", tc.files)
			var contacted string
			config := commandConfig{Auth: ClientConfig{
				Env: tc.env, ConfigDir: t.TempDir(),
				HTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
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
			if contacted != tc.host || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("contacted %q, err %v; want %q, %q", contacted, err, tc.host, tc.err)
			}
			if selection != none && testfiles.Read(t, config.Auth.ConfigDir, "config.json") != selection {
				t.Fatal("a command other than a completed login changed the selection")
			}
		})
	}
}

func TestAppTokenIsForTheEndpoint(t *testing.T) {
	t.Parallel()
	var refreshes []string
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	mountDeviceAuth(t, mux, func() string { return server.URL + "/" }, nil, 120, 1, func(w http.ResponseWriter, r *http.Request) {
		refreshes = append(refreshes, r.FormValue("refresh_token")+"|"+r.FormValue("resource"))
		writeJSON(w, map[string]any{
			"token_type": "Bearer", "access_token": r.FormValue("resource") + strings.Repeat("=", 4<<10),
			"refresh_token": fmt.Sprintf("refresh-%d", len(refreshes)), "expires_in": 3600,
		})
	})
	dir := t.TempDir()
	config := ClientConfig{Origin: server.URL, ConfigDir: dir, HTTPClient: server.Client()}
	session := must(protocol.SessionAudience(server.URL, protocol.ModeDevelopment, "calm-fox-42"))(t)
	seedAdminCredentials(t, newManager(t, server, dir), oauth2.Token{
		AccessToken: "control", RefreshToken: "refresh-0", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour),
	})
	endpoints := []string{"https://example.com/mcp/app", server.URL + "/mcp/app", session + "/mcp", session + "/mcp"}
	for i := range 20 {
		endpoints = append(endpoints, fmt.Sprintf("%s/mcp/app-%d", session, i))
	}
	for i, ep := range endpoints {
		want := ep
		if i == 0 {
			want = ""
		}
		if token, err := config.AppToken(t.Context(), ep); strings.TrimRight(token, "=") != want || err != nil {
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
	h.start(t)
	h.run.Clock = testingclock.NewFakeClock(time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC))
	columnGap := regexp.MustCompile(` {2,}`)
	for _, tc := range []struct {
		args             []string
		hookFailure, err string
		updates, output  []string
	}{
		{args: []string{"app", "list"}, output: []string{"s-one 8m chat https://s-one.example/chat/mcp image registry.example/chat@", "s-one 8m other - ", "s-two - chat", "s-two - draft - source", "s-three - hf - remote huggingface.co public huggingface.co:443", "s-empty 23h59m -\n"}},
		{args: []string{"access", "set", "chat", "oauth", "app:chat:read"}, updates: []string{`s-one remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]}}},"name":"chat"}`, `s-two remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]},"callers":["other"]}},"name":"chat"}`}, output: []string{"chat access in dev session s-one: ", "chat access in dev session s-two: "}},
		{args: []string{"app", "remove", "chat"}, updates: []string{"s-one remove=chat", "s-two remove=chat"}, output: []string{"Removed chat from dev session s-one.", "Removed chat from dev session s-two."}},
		{args: []string{"app", "remove", "chat", "--session", "s-two"}, hookFailure: "BackoffLimitExceeded", updates: []string{"s-two remove=chat"}, err: "pre-delete: BackoffLimitExceeded"},
		{args: []string{"app", "get", "chat"}, output: []string{"# dev session s-one", "# dev session s-two"}},
		{args: []string{"access", "set", "chat", "public", "--callers", "finance,live"}, updates: []string{`s-one remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`, `s-two remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`}},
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
		{args: []string{"deploy", "hosted=https://mcp.example/mcp", "fresh=https://mcp.example/mcp"}, updates: []string{`production remove= {"access":{"server":{"oauth":{}}},"name":"fresh","remote":{"url":"https://mcp.example/mcp"}} {"access":{"server":{"oauth":{"scopes":["app:hosted:read"]}}},"name":"hosted","registries":[],"remote":{"url":"https://mcp.example/mcp"}}`}},
		{args: []string{"access", "delete", "chat/send_message"}, err: "dev session s-one: chat/send_message has no rule"},
	} {
		updates, hookFailure = nil, tc.hookFailure
		var out bytes.Buffer
		err := executeCommand(t.Context(), tc.args, &out, nil, h.run)
		if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Fatalf("holon %v: err=%v, want %q", tc.args, err, tc.err)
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
}

func TestConfigurationCommands(t *testing.T) {
	h := newRunHarness(t)
	var sent []string
	h.control.Handle([]string{protocol.ToolSetValue, protocol.ToolDeleteValue, protocol.ToolGetEgress, protocol.ToolSetEgress}, nil, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = append(sent, strings.TrimSuffix(r.Host, h.baseHost)+" "+toolName(r)+" "+string(body))
		var input protocol.SetEgressRequest
		_ = json.Unmarshal(body, &input)
		writeJSON(w, protocol.EgressResponse{AppEgressPolicy: input.Policy, Revision: "1"})
	})
	h.start(t)
	var out bytes.Buffer
	for _, args := range [][]string{
		{"config", "set", "alpha", "API_URL", "https://example.test"}, {"config", "delete", "alpha", "API_URL", "--env", "prod"},
		{"egress", "set", "alpha", "api.example.com:443"}, {"egress", "set", "alpha"}, {"egress", "delete", "*"},
	} {
		ok(t, executeCommand(t.Context(), args, &out, nil, h.run))
	}
	ok(t, executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY", "--session", "s-one"}, strings.NewReader("piped-secret\n"), &out, nil, h.run))
	if err := executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("\n"), nil, nil, h.run); err == nil || !strings.Contains(err.Error(), "secret value is empty") {
		t.Fatalf("empty secret: %v", err)
	}
	if err := executeCommandWithInput(t.Context(), []string{"secret", "set", "alpha", "API_KEY"}, strings.NewReader("sensitive\n\n"), nil, nil, h.run); err == nil || strings.Contains(err.Error(), "sensitive") {
		t.Fatalf("invalid value diagnostics: %v", err)
	}
	want := []string{
		`dev. set_value {"apps":["alpha"],"kind":"config","variable":"API_URL","value":"https://example.test"}`,
		`admin. delete_value {"apps":["alpha"],"kind":"config","variable":"API_URL"}`,
		`admin. get_egress {"app":"alpha"}`, `admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[{"host":"api.example.com","ports":[443]}]}}`,
		`admin. get_egress {"app":"alpha"}`, `admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[]}}`,
		`admin. get_egress {"app":"*"}`, `admin. set_egress {"app":"*","expectedRevision":"1","policy":{}}`,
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
		writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.2Z", "app": "alpha", "body": traceback, "traceId": "aaaa"}}})
	})
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"items": []protocol.SessionResponse{{Name: "gentle-otter-482", Apps: []protocol.App{{Name: "alpha"}}}, {Name: "quiet-heron-7"}}})
	})
	for _, s := range []string{"gentle-otter-482", "quiet-heron-7"} {
		h.mux.HandleFunc("GET /sessions/"+s+"/logs", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "2026-11-09T10:00:00.1Z  alpha "+s+"\n")
		})
	}
	h.start(t)
	var out bytes.Buffer
	ok(t, executeCommand(t.Context(), []string{"logs", "alpha", "--env", "prod"}, &out, nil, h.run))
	local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format("15:04:05")
	if want := local + "  alpha " + traceback + " trace_id=aaaa\n"; out.String() != want {
		t.Fatalf("production = %q, want %q", out.String(), want)
	}
	ctx, cancel := context.WithCancel(t.Context())
	followed := &observedOutput{onWrite: func(string) { cancel() }}
	if err := executeCommand(ctx, []string{"logs", "alpha", "-f"}, followed, nil, h.run); !errors.Is(err, context.Canceled) {
		t.Fatalf("follow = %v", err)
	}
	if want := local + "  alpha gentle-otter-482\n"; followed.String() != want {
		t.Fatalf("followed = %q, want %q", followed.String(), want)
	}
	if err := executeCommand(t.Context(), []string{"logs"}, nil, nil, h.run); err == nil || err.Error() != "choose a development session with --session: gentle-otter-482, quiet-heron-7" {
		t.Fatalf("ambiguous session = %v", err)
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

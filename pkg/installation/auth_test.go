package installation

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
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
					installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
				})
			} else {
				installationtest.MountDeviceAuth(t, mux, func() string { return server.URL + "/" }, func(r *http.Request) {
					if r.URL.Path == "/revoke" {
						revoked = append(revoked, r.FormValue("token"))
					}
				}, 120, 1, func(w http.ResponseWriter, _ *http.Request) {
					installationtest.WriteJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-secret", "refresh_token": "refresh-one", "expires_in": 120})
				})
			}
			control := installationtest.NewControlFixtures(t, mux)
			control.Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(protocol.HeaderAuthorization); got != tc.bearer {
					t.Errorf("authorization = %q, want %q", got, tc.bearer)
				}
				installationtest.WriteJSON(w, struct{}{})
			})
			control.Handle([]string{"get_identity"}, nil, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, map[string]any{"identity": map[string]any{
					"issuer": "https://identity.example", "subject": "user-1", "scopes": []string{},
					"profile": map[string]any{"name": "Dev", "email": "dev@example.com"},
				}})
			})
			server = httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)
			config := commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir(), HTTPClient: installationtest.OriginClient(server)}}
			var output, progress strings.Builder
			for _, args := range [][]string{{"login", server.URL}, {"login"}, {"config", "delete", "chat", "REGION", "--env", "prod"}} {
				noErr(t, executeCommand(t.Context(), args, &output, &progress, config))
			}
			if tc.bearer != "" && !strings.Contains(progress.String(), "ABCD-EFGH") {
				t.Fatalf("device instructions: %q", progress.String())
			}
			signedIn := "Signed in to " + server.URL + " as dev@example.com\n"
			if tc.bearer == "" {
				signedIn = "Connected to " + server.URL + " (authentication disabled)\n"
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
				_ = filepath.WalkDir(config.Auth.ConfigDir, func(path string, entry fs.DirEntry, err error) error {
					if err == nil && !entry.IsDir() && !strings.HasSuffix(path, ".lock") {
						rel, _ := filepath.Rel(config.Auth.ConfigDir, path)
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
				if err := executeCommand(t.Context(), []string{"app", "list"}, nil, nil, config); err == nil || err.Error() != "not signed in; run holon login "+server.URL {
					t.Fatalf("signed-out command error = %v", err)
				}
			}
			if got := testfiles.Read(t, config.Auth.ConfigDir, "config.json"); got != fmt.Sprintf(`{"origin":%q}`, server.URL) {
				t.Fatalf("saved client configuration = %q", got)
			}
		})
	}
}

func TestMachineCredentials(t *testing.T) {
	t.Parallel()
	machineConfig := func(server *httptest.Server) commandConfig {
		return commandConfig{Auth: ClientConfig{
			Env:        []string{"HOLON_ORIGIN=" + server.URL, "HOLON_CLIENT_ID=ci-deployer", "HOLON_CLIENT_SECRET=ci-secret"},
			HTTPClient: installationtest.OriginClient(server), ConfigDir: t.TempDir(),
		}}
	}
	for _, tc := range []struct {
		name, body string
		status     int
		wantErr    bool
	}{
		{"valid", `{"access_token":"machine-token","token_type":"Bearer"}`, 200, false},
		{"invalid secret", `{"error":"invalid_client","error_description":"ci-secret"}`, 401, true},
		{"invalid token", `{"access_token":"invalid token ci-secret","token_type":"Bearer"}`, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := installationtest.MachineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
				if id, secret, _ := r.BasicAuth(); id != "ci-deployer" || secret != "ci-secret" || r.PostFormValue("client_assertion") != "" || r.PostFormValue("scope") != "" {
					t.Error("incorrect machine token request")
				}
				w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			called := false
			installationtest.NewControlFixtures(t, server.Config.Handler.(*http.ServeMux)).Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-token" {
					t.Error("machine token missing")
				}
				installationtest.WriteJSON(w, struct{}{})
			})
			cfg := machineConfig(server)
			cfg.Auth.Env = append(cfg.Auth.Env, "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1")
			var output strings.Builder
			err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, &output, &output, cfg)
			if (err != nil) != tc.wantErr || called == tc.wantErr || strings.Contains(fmt.Sprint(err)+output.String(), "ci-secret") || strings.Contains(output.String(), "machine-token") {
				t.Fatalf("error = %v, called = %t, output = %q", err, called, output.String())
			}
			if files, err := os.ReadDir(cfg.Auth.ConfigDir); err != nil || len(files) != 0 {
				t.Fatalf("machine authentication wrote local credentials: files=%v error=%v", files, err)
			}
		})
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
	}))
	defer server.Close()
	wantErr(t, executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, machineConfig(server)), "requires an identity-enabled installation")
	if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, machineConfig(server)); err == nil {
		t.Fatal("machine logout succeeded")
	}
}

func TestAppTokenIsForTheEndpoint(t *testing.T) {
	t.Parallel()
	var refreshes []string
	mux := http.NewServeMux()
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	installationtest.MountDeviceAuth(t, mux, func() string { return server.URL + "/" }, nil, 120, 1, func(w http.ResponseWriter, r *http.Request) {
		refreshes = append(refreshes, r.FormValue("refresh_token")+"|"+r.FormValue("resource"))
		installationtest.WriteJSON(w, map[string]any{
			"token_type": "Bearer", "access_token": r.FormValue("resource") + strings.Repeat("=", 4<<10),
			"refresh_token": fmt.Sprintf("refresh-%d", len(refreshes)), "expires_in": 3600,
		})
	})
	dir := t.TempDir()
	config := ClientConfig{Origin: server.URL, ConfigDir: dir, HTTPClient: server.Client()}
	session, err := protocol.SessionAudience(server.URL, protocol.ModeDevelopment, "calm-fox-42")
	noErr(t, err)
	seedAdminCredentials(t, newManager(t, server, dir), oauth2.Token{
		AccessToken: "control", RefreshToken: "refresh-0", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour),
	})
	endpoints := []string{"https://example.com/mcp/app", server.URL + "/mcp/app", session + "/mcp", session + "/mcp"}
	for i := range 20 {
		endpoints = append(endpoints, fmt.Sprintf("%s/mcp/app-%d", session, i))
	}
	for i, endpoint := range endpoints {
		want := endpoint
		if i == 0 {
			want = ""
		}
		if token, err := config.AppToken(t.Context(), endpoint); strings.TrimRight(token, "=") != want || err != nil {
			t.Fatalf("%s: token=%.40q error=%v", endpoint, token, err)
		}
	}
	var want []string
	for i, endpoint := range slices.Compact(endpoints[1:]) {
		want = append(want, fmt.Sprintf("refresh-%d|%s", i, endpoint))
	}
	if !slices.Equal(refreshes, want) {
		t.Fatalf("refreshes = %v, want %v", refreshes, want)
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
			cfg := commandConfig{Auth: ClientConfig{
				Env: tc.env, ConfigDir: t.TempDir(),
				HTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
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
				testfiles.Write(t, cfg.Auth.ConfigDir, map[string]string{"config.json": selection})
			}
			var err error
			if tc.resource != "" {
				_, err = cfg.Auth.AppToken(t.Context(), tc.resource)
			} else {
				err = executeCommand(t.Context(), tc.args, nil, nil, cfg)
			}
			if contacted != tc.host || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("contacted %q, err %v; want %q, %q", contacted, err, tc.host, tc.err)
			}
			if selection != none && testfiles.Read(t, cfg.Auth.ConfigDir, "config.json") != selection {
				t.Fatal("a command other than a completed login changed the selection")
			}
		})
	}
}

package installation

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
			var revoked, refreshes []string
			var down, forApps atomic.Bool
			if tc.bearer == "" {
				mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
					installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
				})
			} else {
				installationtest.MountDeviceAuth(t, mux, func() string { return server.URL + "/" }, func(r *http.Request) {
					if r.URL.Path == "/revoke" {
						revoked = append(revoked, r.FormValue("token"))
					}
				}, 120, 1, func(w http.ResponseWriter, r *http.Request) {
					if forApps.Load() {
						refreshes = append(refreshes, r.FormValue("refresh_token")+"|"+r.FormValue("resource"))
						installationtest.WriteJSON(w, map[string]any{
							"token_type": "Bearer", "access_token": r.FormValue("resource") + strings.Repeat("=", 4<<10),
							"refresh_token": fmt.Sprintf("refresh-%d", len(refreshes)), "expires_in": 3600,
						})
						return
					}
					installationtest.WriteJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-secret", "refresh_token": "refresh-0", "expires_in": 120})
				})
			}
			control := installationtest.NewControlFixtures(t, mux)
			control.Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get(protocol.HeaderAuthorization); got != tc.bearer {
					t.Errorf("authorization = %q, want %q", got, tc.bearer)
				}
				installationtest.WriteJSON(w, struct{}{})
			})
			control.Handle([]string{protocol.ToolGetIdentity}, nil, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, map[string]any{"identity": map[string]any{
					"issuer": "https://identity.example", "subject": "user-1", "scopes": []string{},
					"profile": map[string]any{"name": "Dev", "email": "dev@example.com"},
				}})
			})
			server = httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)
			base := installationtest.OriginClient(server)
			config := commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir(), HTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
				if down.Load() {
					return nil, errors.New("unreachable")
				}
				return base.Transport.RoundTrip(r)
			})}}
			var output, progress strings.Builder
			for _, args := range [][]string{{"login", server.URL}, {"login"}, {"config", "delete", "chat", "REGION", "--env", "prod"}} {
				if err := executeCommand(t.Context(), args, &output, &progress, config); err != nil {
					t.Fatal(err)
				}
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
			for _, secret := range []string{"access-secret", "device-secret", "refresh-0"} {
				if strings.Contains(output.String()+progress.String(), secret) {
					t.Fatal("login exposed a credential")
				}
			}
			if tc.bearer != "" && !tc.down {
				forApps.Store(true)
				session, err := protocol.SessionAudience(server.URL, protocol.ModeDevelopment, "calm-fox-42")
				if err != nil {
					t.Fatal(err)
				}
				endpoints := []string{"https://example.com/mcp/app", server.URL + "/mcp/app", session + "/mcp", session + "/mcp"}
				for i := range 20 {
					endpoints = append(endpoints, fmt.Sprintf("%s/mcp/app-%d", session, i))
				}
				for i, endpoint := range endpoints {
					want := endpoint
					if i == 0 {
						want = ""
					}
					if token, err := config.Auth.AppToken(t.Context(), endpoint); strings.TrimRight(token, "=") != want || err != nil {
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

func signIn(t *testing.T, auth ClientConfig, origin string, mux *http.ServeMux) {
	t.Helper()
	auth.Origin = ""
	auth.HTTPClient = installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.Host = r.URL.Host
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, clone)
		return rec.Result(), nil
	})
	synctest.Test(t, func(t *testing.T) {
		if err := executeCommand(t.Context(), []string{"login", origin}, nil, nil, commandConfig{Auth: auth}); err != nil {
			t.Fatalf("login %s: %v", origin, err)
		}
		time.Sleep(time.Minute)
	})
}

func machineTestConfig(t *testing.T, server *httptest.Server) commandConfig {
	t.Helper()
	return commandConfig{Auth: ClientConfig{
		Env:        []string{"HOLON_ORIGIN=" + server.URL, "HOLON_CLIENT_ID=ci-deployer", "HOLON_CLIENT_SECRET=ci-secret"},
		HTTPClient: installationtest.OriginClient(server), ConfigDir: t.TempDir(),
	}}
}

func TestMachineCredentials(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"valid", 200, `{"access_token":"machine-token","token_type":"Bearer"}`, false},
		{"invalid secret", 401, `{"error":"invalid_client","error_description":"ci-secret"}`, true},
		{"invalid token", 200, `{"access_token":"invalid token ci-secret","token_type":"Bearer"}`, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			server := installationtest.MachineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
				if id, secret, _ := r.BasicAuth(); id != "ci-deployer" || secret != "ci-secret" || r.PostFormValue("client_assertion") != "" || r.PostFormValue("scope") != "" {
					t.Error("incorrect machine token request")
				}
				w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
				w.WriteHeader(scenario.status)
				_, _ = io.WriteString(w, scenario.body)
			})
			called := false
			installationtest.NewControlFixtures(t, server.Config.Handler.(*http.ServeMux)).Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				called = true
				if r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-token" {
					t.Error("machine token missing")
				}
				installationtest.WriteJSON(w, struct{}{})
			})
			config := machineTestConfig(t, server)
			config.Auth.Env = append(config.Auth.Env, "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1")
			var output strings.Builder
			err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, &output, &output, config)
			if (err != nil) != scenario.wantErr || called == scenario.wantErr || strings.Contains(fmt.Sprint(err)+output.String(), "ci-secret") || strings.Contains(output.String(), "machine-token") {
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
		installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
	}))
	defer server.Close()
	if err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, machineTestConfig(t, server)); err == nil {
		t.Fatal("machine authentication succeeded on anonymous installation")
	}
	if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, machineTestConfig(t, server)); err == nil {
		t.Fatal("machine logout succeeded")
	}
}

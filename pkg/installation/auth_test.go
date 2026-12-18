package installation

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/oauth2"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func newAuthTestServer(t *testing.T, tokenHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	var server *httptest.Server
	installationtest.MountDeviceAuth(t, mux, func() string { return server.URL + "/" }, nil, 120, 1, tokenHandler)
	server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	return server
}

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
			for _, secret := range []string{"access-secret", "device-secret", "refresh-one"} {
				if strings.Contains(output.String()+progress.String(), secret) {
					t.Fatal("login exposed a credential")
				}
			}
			tokens := filepath.Join(config.Auth.ConfigDir, "remotes", "*.tokens.json")
			files, _ := filepath.Glob(tokens)
			if tc.bearer == "" && len(files) != 0 || tc.bearer != "" && len(files) != 1 {
				t.Fatalf("token files=%v", files)
			}
			if tc.down {
				server.Close()
			}
			err := executeCommand(t.Context(), []string{"logout"}, nil, nil, config)
			if tc.down != (err != nil) {
				t.Fatalf("logout error = %v, want error %v", err, tc.down)
			}
			if files, _ := filepath.Glob(tokens); len(files) != 0 {
				t.Fatalf("logout retained tokens: %v", files)
			}
			if tc.bearer != "" && !tc.down {
				if !slices.Equal(revoked, []string{"refresh-one"}) {
					t.Fatalf("revoked tokens = %v", revoked)
				}
				err := executeCommand(t.Context(), []string{"app", "list"}, nil, nil, config)
				if want := "not signed in; run holon login " + server.URL; err == nil || err.Error() != want {
					t.Fatalf("signed-out command error = %v, want %q", err, want)
				}
			}
			assertSavedOrigin(t, config.Auth.ConfigDir, server.URL)
		})
	}
}

func TestTerminalSignIn(t *testing.T) {
	t.Parallel()
	var once sync.Once
	entered, release := make(chan struct{}), make(chan struct{})
	server := newAuthTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("refresh_token") == "revoked" {
			w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
			w.WriteHeader(http.StatusBadRequest)
			installationtest.WriteJSON(w, map[string]string{"error": "invalid_grant"})
			return
		}
		once.Do(func() { close(entered) })
		<-release
		installationtest.WriteJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-secret", "refresh_token": "refresh-secret", "expires_in": 120})
	})
	dir := t.TempDir()
	atTerminal := func() *Client {
		manager := newManager(t, server, dir)
		manager.interactive = true
		return manager
	}
	expired := atTerminal()
	seedAdminCredentials(t, expired, oauth2.Token{AccessToken: "expired", RefreshToken: "revoked", TokenType: "Bearer", Expiry: time.Unix(1, 0)})
	done := make(chan error, 1)
	go func() { _, err := expired.controlToken(t.Context()); done <- err }()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	logout := commandConfig{Auth: ClientConfig{Origin: server.URL, ConfigDir: dir, HTTPClient: installationtest.OriginClient(server)}}
	if err := executeCommand(ctx, []string{"logout"}, nil, nil, logout); err != nil {
		t.Fatalf("logout while another command signs in: %v", err)
	}
	close(release)
	if err := <-done; !errors.Is(err, errCredentialChanged) {
		t.Fatalf("sign-in after logout: %v, want %v", err, errCredentialChanged)
	}
	if token, err := atTerminal().controlToken(t.Context()); err != nil || token != "access-secret" {
		t.Fatalf("signed-out terminal command token=%q error=%v", token, err)
	}
}

func TestDeviceLoginFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, code, path, discovery string
		expires                     int64
		cancel                      bool
		want                        error
	}{
		{name: "initiation", code: "invalid_request", path: "/device-authorization", want: errOAuthFailed},
		{name: "wrong issuer", discovery: `{"issuer":"https://foreign.example/"}`, want: errOAuthFailed},
		{
			name:      "insecure token endpoint",
			discovery: `{"issuer":"https://identity.example/","token_endpoint":"http://identity.example/token"}`, want: errMalformedResponse,
		},
		{name: "insecure device endpoint", discovery: `{"issuer":"https://identity.example/","token_endpoint":"https://identity.example/token",` +
			`"device_authorization_endpoint":"http://identity.example/device"}`, want: errMalformedResponse},
		{name: "insecure revocation endpoint", discovery: `{"issuer":"https://identity.example/","token_endpoint":"https://identity.example/token",` +
			`"revocation_endpoint":"http://identity.example/revoke"}`, want: errMalformedResponse},
		{name: "denied", code: "access_denied", want: errDeviceDenied},
		{name: "expired", code: "authorization_pending", expires: 2, want: errDeviceExpired},
		{name: "cancelled", code: "authorization_pending", cancel: true, want: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(defaultHTTPTimeout)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				mux := http.NewServeMux()
				fail := func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
					w.WriteHeader(http.StatusBadRequest)
					installationtest.WriteJSON(w, map[string]string{"error": test.code, "error_description": "refresh-secret"})
					if test.cancel {
						cancel()
					}
				}
				installationtest.MountDeviceAuth(t, mux, func() string { return "https://identity.example/" }, nil, test.expires, 1, fail)
				client := installationtest.HTTPClient(func(request *http.Request) (*http.Response, error) {
					response := httptest.NewRecorder()
					if request.URL.Path == test.path {
						fail(response, request)
					} else if request.URL.Path == "/.well-known/openid-configuration" && test.discovery != "" {
						_, _ = io.WriteString(response, test.discovery)
					} else {
						mux.ServeHTTP(response, request)
					}
					return response.Result(), nil
				})
				path := t.TempDir()
				previous := `{"oauth":null,"version":"previous"}`
				config := ClientConfig{Origin: "https://identity.example", ConfigDir: path, HTTPClient: client}
				manager, err := newLocalAuthManager(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := writePrivateFile(manager.statePath, []byte(previous)); err != nil {
					t.Fatal(err)
				}
				testfiles.Write(t, path, map[string]string{"config.json": `{"origin":"https://previous.example"}`})
				err = executeCommand(ctx, []string{"login", "https://identity.example"}, nil, nil, commandConfig{Auth: config})
				if !errors.Is(err, test.want) || strings.Contains(err.Error(), "refresh-secret") {
					t.Fatalf("login error = %v, want %v", err, test.want)
				}
				assertSavedOrigin(t, path, "https://previous.example")
				if saved, err := os.ReadFile(manager.statePath); err != nil || string(saved) != previous {
					t.Fatalf("failed login changed existing authentication state: %v", err)
				}
			})
		})
	}
}

func newManager(t *testing.T, server *httptest.Server, path string) *Client {
	t.Helper()
	manager, err := NewClient(t.Context(), ClientConfig{
		Origin: server.URL, ConfigDir: path, HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestInstallationInfoThatStopsACommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, location, body, want string }{
		{name: "another installation", body: `{"installation":{"origin":"https://other.example","uid":"installation"},"oauth":null}`, want: "malformed response"},
		{name: "unknown field", body: `{"installation":{"origin":"ORIGIN","uid":"installation"},"oauth":null,"future":true}`, want: "malformed response"},
		{name: "moved", location: "https://moved.example/", want: "this installation moved to https://moved.example; run holon login https://moved.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.location != "" {
					http.Redirect(w, r, tc.location, http.StatusPermanentRedirect)
				}
				_, _ = io.WriteString(w, strings.ReplaceAll(tc.body, "ORIGIN", "https://"+r.Host))
			}))
			t.Cleanup(server.Close)
			config := commandConfig{Auth: ClientConfig{Origin: server.URL, ConfigDir: t.TempDir(), HTTPClient: installationtest.OriginClient(server)}}
			if err := executeCommand(t.Context(), []string{"app", "list"}, nil, nil, config); err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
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
		name   string
		status int
		body   string
		want   error
	}{
		{"valid", 200, `{"access_token":"machine-token","token_type":"Bearer"}`, nil},
		{"invalid secret", 401, `{"error":"invalid_client","error_description":"ci-secret"}`, errOAuthFailed},
		{"invalid token", 200, `{"access_token":"invalid token ci-secret","token_type":"Bearer"}`, errMalformedResponse},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			server := installationtest.MachineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
				if id, secret, _ := r.BasicAuth(); id != "ci-deployer" || secret != "ci-secret" || r.PostFormValue("client_assertion") != "" {
					t.Error("incorrect machine token request")
				}
				w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
				w.WriteHeader(scenario.status)
				_, _ = io.WriteString(w, scenario.body)
			})
			installationtest.NewControlFixtures(t, server.Config.Handler.(*http.ServeMux)).Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-token" {
					t.Error("machine token missing")
				}
				installationtest.WriteJSON(w, struct{}{})
			})
			config := machineTestConfig(t, server)
			config.Auth.Env = append(config.Auth.Env, "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1")
			var output strings.Builder
			err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, &output, &output, config)
			if !errors.Is(err, scenario.want) || strings.Contains(fmt.Sprint(err)+output.String(), "ci-secret") || strings.Contains(output.String(), "machine-token") {
				t.Fatalf("error = %v, output = %q", err, output.String())
			}
			if files, err := os.ReadDir(config.Auth.ConfigDir); err != nil || len(files) != 0 {
				t.Fatalf("machine authentication wrote local credentials: files=%v error=%v", files, err)
			}
		})
	}
	for _, env := range [][]string{
		{"HOLON_CLIENT_ID=ci-deployer"},
		{"HOLON_CLIENT_ID=", "HOLON_CLIENT_SECRET="},
	} {
		config := commandConfig{Auth: ClientConfig{Env: env, Origin: "https://unused.example", ConfigDir: t.TempDir()}}
		if err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, config); err == nil ||
			!strings.Contains(err.Error(), "requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together") {
			t.Fatalf("incomplete credentials fell back: %v", err)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}})
	}))
	defer server.Close()
	if err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, nil, nil, machineTestConfig(t, server)); err == nil ||
		!strings.Contains(err.Error(), "requires an identity-enabled installation") {
		t.Fatalf("machine authentication on anonymous installation: %v", err)
	}
	github := machineTestConfig(t, server).Auth
	github.Env = append(github.Env[:1], "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1")
	if manager, err := NewClient(t.Context(), github); err != nil {
		t.Fatalf("GitHub Actions token on anonymous installation: %v", err)
	} else if token, err := manager.controlToken(t.Context()); token != "" || err != nil {
		t.Fatalf("anonymous installation token = %q, %v", token, err)
	}
	if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, machineTestConfig(t, server)); err == nil {
		t.Fatalf("machine logout = %v", err)
	}
}

func TestGitHubActionsSignIn(t *testing.T) {
	t.Parallel()
	const subject = "repo:acme/website:pull_request"
	var issued []string
	exchanged, status, refusal := 0, http.StatusOK, ""
	server := installationtest.MachineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertion := r.PostFormValue("client_assertion")
		if _, _, basic := r.BasicAuth(); basic || r.PostForm.Has("client_id") || r.PostForm.Has("client_secret") || len(issued) != exchanged+1 ||
			assertion != issued[exchanged] || r.PostFormValue("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
			t.Errorf("token request %v, want only the GitHub token issued since the last exchange", r.PostForm)
		}
		exchanged++
		if status == http.StatusOK {
			installationtest.WriteJSON(w, map[string]any{"access_token": "token-for-" + r.PostFormValue("resource"), "token_type": "Bearer", "expires_in": 300})
			return
		}
		w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, refusal)
	})
	server.Config.Handler.(*http.ServeMux).HandleFunc("/token-request", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(protocol.HeaderAuthorization) != "Bearer runner-secret" || r.URL.Query().Get("audience") != "https://identity.example/realm" {
			t.Error("GitHub token request without the runner's token or the issuer as audience")
		}
		claims, _ := json.Marshal(map[string]any{"sub": subject, "jti": len(issued)})
		issued = append(issued, "e30."+base64.RawURLEncoding.EncodeToString(claims)+".c2ln")
		installationtest.WriteJSON(w, map[string]string{"value": issued[len(issued)-1]})
	})
	config := machineTestConfig(t, server).Auth
	config.Env = append(config.Env[:1], "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token-request?api-version=2.0", "ACTIONS_ID_TOKEN_REQUEST_TOKEN=runner-secret")
	manager, err := NewClient(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	admin := installationtest.AdminAudience(server.URL)
	for _, audience := range []string{admin, admin + "/other"} {
		if token, err := manager.resourceToken(t.Context(), audience); err != nil || token.AccessToken != "token-for-"+audience {
			t.Fatalf("%s: %v %v", audience, token, err)
		}
	}
	status, refusal = http.StatusServiceUnavailable, ""
	if _, err := manager.resourceToken(t.Context(), admin+"/unavailable"); !errors.Is(err, errOAuthFailed) {
		t.Fatalf("unavailable sign-in server: %v", err)
	}
}

func oidcToken(issuer, subject string) string {
	claims, _ := json.Marshal(map[string]string{"iss": issuer, "sub": subject})
	return "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
}

func TestRefusedCITokenSaysWhereToTrustIt(t *testing.T) {
	t.Parallel()
	const github = "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token-request?api-version=2.0"
	for _, tc := range []struct{ trust, env, next string }{
		{"", github,
			"subject repo:acme/website:pull_request from https://token.actions.githubusercontent.com; the installation's administrator must trust it"},
		{"https://trust.example/connect/?team=a", github,
			"subject repo:acme/website:pull_request from https://token.actions.githubusercontent.com; connect it at https://trust.example/connect/?connect=HOST&issuer=https%3A%2F%2Ftoken.actions.githubusercontent.com&subject=repo%3Aacme%2Fwebsite%3Apull_request&team=a"},
		{"https://trust.example/connect/", "HOLON_ID_TOKEN=" + oidcToken("https://ci.example", "project:acme/website:main"),
			"subject project:acme/website:main from https://ci.example; connect it at https://trust.example/connect/?connect=HOST&issuer=https%3A%2F%2Fci.example&subject=project%3Aacme%2Fwebsite%3Amain"},
	} {
		server := installationtest.TrustingMachineAuthServer(t, tc.trust, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
		})
		server.Config.Handler.(*http.ServeMux).HandleFunc("/token-request", func(w http.ResponseWriter, _ *http.Request) {
			installationtest.WriteJSON(w, map[string]string{"value": oidcToken("https://token.actions.githubusercontent.com", "repo:acme/website:pull_request")})
		})
		config := machineTestConfig(t, server).Auth
		config.Env = append(config.Env[:1], tc.env, "ACTIONS_ID_TOKEN_REQUEST_TOKEN=runner-secret")
		manager, err := NewClient(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		_, err = manager.controlToken(t.Context())
		want := strings.ReplaceAll(tc.next, "HOST", url.QueryEscape(strings.TrimPrefix(server.URL, "https://")))
		if err == nil || !strings.HasSuffix(err.Error(), want) || strings.Contains(err.Error(), "c2ln") || strings.Contains(err.Error(), "runner-secret") {
			t.Errorf("%s with trust page %q: %v", tc.env, tc.trust, err)
		}
	}
}

func TestCITokenFromTheEnvironmentSignsInOverGitHubs(t *testing.T) {
	t.Parallel()
	token := oidcToken("https://ci.example", "project:acme/website:main")
	var assertions []string
	server := installationtest.MachineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
		if _, _, basic := r.BasicAuth(); basic || r.PostForm.Has("client_id") || r.PostFormValue("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer" {
			t.Errorf("token request %v, want only a client assertion", r.PostForm)
		}
		assertions = append(assertions, r.PostFormValue("client_assertion"))
		installationtest.WriteJSON(w, map[string]any{"access_token": "token-for-" + r.PostFormValue("resource"), "token_type": "Bearer", "expires_in": 300})
	})
	server.Config.Handler.(*http.ServeMux).HandleFunc("/token-request", func(http.ResponseWriter, *http.Request) {
		t.Error("asked GitHub for a token beside HOLON_ID_TOKEN")
	})
	config := machineTestConfig(t, server).Auth
	config.Env = append(config.Env[:1], "HOLON_ID_TOKEN="+token, "ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token-request?api-version=2.0")
	manager, err := NewClient(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	admin := installationtest.AdminAudience(server.URL)
	if access, err := manager.controlToken(t.Context()); err != nil || access != "token-for-"+admin || !slices.Equal(assertions, []string{token}) {
		t.Fatalf("access %q, assertions %v: %v", access, assertions, err)
	}
	config.Env = append(config.Env[:1], "HOLON_ID_TOKEN="+token+" ")
	if _, err := NewClient(t.Context(), config); err == nil || !strings.Contains(err.Error(), "HOLON_ID_TOKEN") {
		t.Fatalf("a malformed HOLON_ID_TOKEN: %v", err)
	}
}

func TestInstallationNamingAMalformedTrustPageIsRefused(t *testing.T) {
	t.Parallel()
	for _, trust := range []string{"http://trust.example/connect/", "https://user@trust.example/connect/", "https://trust.example/connect/#a", "/connect/"} {
		server := installationtest.TrustingMachineAuthServer(t, trust, func(http.ResponseWriter, *http.Request) {})
		if _, err := NewClient(t.Context(), machineTestConfig(t, server).Auth); !errors.Is(err, errMalformedResponse) {
			t.Errorf("%s: %v", trust, err)
		}
	}
}

func TestConcurrentAuthentication(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	var authorizations atomic.Int32
	server := newAuthTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "refresh-one" {
			t.Error("replayed a rotated refresh token")
		}
		if authorizations.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		installationtest.WriteJSON(w, map[string]any{"access_token": "shared-access", "token_type": "Bearer", "refresh_token": "refresh-two", "expires_in": 3600})
	})
	dir := t.TempDir()
	seedAdminCredentials(t, newManager(t, server, dir), oauth2.Token{
		AccessToken: "expired", RefreshToken: "refresh-one",
		TokenType: "Bearer", Expiry: time.Unix(1, 0),
	})
	tokens := make(chan error, 2)
	refresh := func(manager *Client) {
		token, err := manager.controlToken(ctx)
		if err == nil && token != "shared-access" {
			err = fmt.Errorf("unexpected token %q", token)
		}
		tokens <- err
	}
	go refresh(newManager(t, server, dir))
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waiting, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if _, err := newManager(t, server, dir).controlToken(waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command waiting for the refresh: %v, want %v", err, context.DeadlineExceeded)
	}
	go refresh(newManager(t, server, dir))
	other := newAuthTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"access_token": "other-access", "token_type": "Bearer", "refresh_token": "other-refresh", "expires_in": 3600})
	})
	if err := newManager(t, other, dir).loginInteractive(ctx); err != nil {
		t.Fatalf("another remote's authentication was blocked: %v", err)
	}
	close(release)
	for range 2 {
		if err := <-tokens; err != nil {
			t.Fatal(err)
		}
	}
	if authorizations.Load() != 1 {
		t.Fatalf("concurrent clients exchanged credentials %d times", authorizations.Load())
	}
}

func TestResourceTokenCacheIsPerAudience(t *testing.T) {
	var requests []string
	server := installationtest.MachineAuthServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.FormValue("resource")+"|"+r.FormValue("scope"))
		installationtest.WriteJSON(w, map[string]any{"access_token": fmt.Sprintf("token-%d", len(requests)), "token_type": "Bearer", "expires_in": 3600})
	})
	manager, err := NewClient(t.Context(), machineTestConfig(t, server).Auth)
	if err != nil {
		t.Fatal(err)
	}
	audience := installationtest.AdminAudience(server.URL)
	token, err := manager.controlToken(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if requests[0] != audience+"|" {
		t.Fatalf("wrong control token request: %s", requests[0])
	}
	other, err := manager.resourceToken(t.Context(), audience+"/other")
	if err != nil || other.AccessToken == token {
		t.Fatalf("audience cache collision: %v %v", requests, err)
	}
}

func seedAdminCredentials(t *testing.T, manager *Client, token oauth2.Token) {
	t.Helper()
	refresh := token.RefreshToken
	token.RefreshToken = ""
	manager.state = authState{
		OAuth: credentialTarget(manager.info.OAuth), Version: "test", Refresh: refresh,
		Access: map[string]*oauth2.Token{manager.info.OAuth.AdminAudience: &token},
	}
	if err := manager.withLock(t.Context(), func() error { return manager.writeState(manager.state) }); err != nil {
		t.Fatal(err)
	}
}

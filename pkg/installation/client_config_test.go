package installation

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func assertSavedOrigin(t *testing.T, dir, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Origin string `json:"origin"`
	}
	if err := json.Unmarshal(data, &config); err != nil || config.Origin != want {
		t.Fatalf("saved client configuration = %s, %v; want origin %s", data, err, want)
	}
}

func TestClientOriginPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, environment string
		flag              bool
	}{
		{name: "flag bare host", flag: true, environment: "invalid"},
		{name: "environment with a trailing slash", environment: "SELECTED/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			server := httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)
			mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: server.URL, UID: "installation"}})
			})
			installationtest.NewControlFixtures(t, mux).Handle([]string{protocol.ToolDeleteValue}, nil, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, struct{}{})
			})
			config := commandConfig{Auth: ClientConfig{
				Env:       []string{"HOLON_ORIGIN=" + strings.ReplaceAll(tc.environment, "SELECTED", server.URL)},
				ConfigDir: t.TempDir(), HTTPClient: installationtest.OriginClient(server),
			}}
			testfiles.Write(t, config.Auth.ConfigDir, map[string]string{"config.json": "invalid"})
			args := []string{"config", "delete", "chat", "REGION", "--env", "prod"}
			if tc.flag {
				args = append(args, "--origin", strings.TrimPrefix(server.URL, "https://"))
			}
			if err := executeCommand(t.Context(), args, nil, nil, config); err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(filepath.Join(config.Auth.ConfigDir, "config.json")); err != nil || string(data) != "invalid" {
				t.Fatalf("ordinary command changed selection: %s, %v", data, err)
			}
		})
	}
}

func TestProjectOrigin(t *testing.T) {
	project := map[string]string{manifestFileName: "origin: project.example\n" + alphaManifest, "other.yaml": "origin: https://other.example/\n" + alphaManifest}
	configDelete := []string{"config", "delete", "alpha", "REGION"}
	session, _ := protocol.SessionAudience("https://project.example", protocol.ModeDevelopment, "s1")
	for _, tc := range []struct {
		name, host, err, resource string
		files                     map[string]string
		args, env                 []string
	}{
		{name: "holon.yaml before the saved selection", files: project, args: configDelete, host: "project.example"},
		{name: "the file named by --file", files: project, args: []string{"deploy", "--file", "other.yaml"}, host: "other.example"},
		{name: "HOLON_ORIGIN before holon.yaml", files: project, args: configDelete, env: []string{"HOLON_ORIGIN=env.example"}, host: "env.example"},
		{name: "--origin before holon.yaml", files: project, args: append(configDelete, "--origin", "flag.example"), host: "flag.example"},
		{name: "holon list and holon call", files: project, resource: session + "/mcp", host: "project.example"},
		{name: "HOLON_CLIENT_* with only holon.yaml", files: project, args: configDelete, env: []string{"HOLON_CLIENT_ID=ci", "HOLON_CLIENT_SECRET=ci-secret"}, err: "set HOLON_ORIGIN"},
		{name: "GitHub Actions token with only holon.yaml", files: project, args: configDelete, env: []string{"ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1"}, host: "project.example"},
		{name: "invalid origin in holon.yaml", files: map[string]string{manifestFileName: "origin: http://project.example\n" + alphaManifest}, args: configDelete, err: `holon.yaml: origin "http://project.example" is invalid`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			testfiles.Write(t, dir, tc.files)
			var contacted string
			config := commandConfig{Auth: ClientConfig{
				Env: tc.env, ConfigDir: t.TempDir(),
				HTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
					contacted = r.URL.Host
					return nil, errors.New("unreachable")
				}),
			}}
			testfiles.Write(t, config.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://saved.example"}`})
			var err error
			if tc.resource != "" {
				_, err = config.Auth.AppToken(t.Context(), tc.resource)
			} else {
				err = executeCommand(t.Context(), tc.args, nil, nil, config)
			}
			if contacted != tc.host || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("contacted %q, err %v; want %q, %q", contacted, err, tc.host, tc.err)
			}
		})
	}
}

func TestInstallationCommandErrorsBeforeNetwork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, saved, want string
		args              []string
	}{
		{
			name: "empty flag", args: []string{"config", "delete", "chat", "REGION", "--env", "prod", "--origin="},
			saved: `{"origin":"https://saved.example"}`, want: `origin "" is invalid`,
		},
		{name: "insecure login target", args: []string{"login", "http://acme.example"}, want: `origin "http://acme.example" is invalid: expected HOST[:PORT] or https://HOST[:PORT]`},
		{name: "invalid saved selection", saved: `{"origin":"acme.example/console"}`, want: `origin "acme.example/console" is invalid`},
		{name: "malformed saved configuration", saved: `{`, want: "read Holon configuration"},
		{name: "no selection", want: "no Holon installation selected"},
		{name: "empty saved selection", saved: `{"origin":""}`, want: "no Holon installation selected"},
		{name: "conflicting login targets", args: []string{"login", "https://one.example", "--origin", "https://two.example"}, want: "cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			config := commandConfig{
				Auth: ClientConfig{
					ConfigDir: t.TempDir(),
					HTTPClient: installationtest.HTTPClient(func(*http.Request) (*http.Response, error) {
						t.Error("invalid client configuration contacted a server")
						return nil, errors.New("unexpected request")
					}),
				},
			}
			if tc.saved != "" {
				testfiles.Write(t, config.Auth.ConfigDir, map[string]string{"config.json": tc.saved})
			}
			args := tc.args
			if args == nil {
				args = []string{"config", "delete", "chat", "REGION", "--env", "prod"}
			}
			if err := executeCommand(t.Context(), args, nil, nil, config); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid selection: %v; want %s", err, tc.want)
			}
		})
	}
}

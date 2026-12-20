package installation

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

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
				HTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path != protocol.APIPathInfo {
						t.Errorf("unexpected request %s past installation info", r.URL.Path)
					}
					contacted = r.URL.Host
					response := httptest.NewRecorder()
					switch {
					case tc.info != "":
						_, _ = io.WriteString(response, tc.info)
					case tc.moved != "":
						http.Redirect(response, r, tc.moved, http.StatusPermanentRedirect)
					default:
						return nil, errors.New("unreachable")
					}
					return response.Result(), nil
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

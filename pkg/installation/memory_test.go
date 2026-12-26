package installation

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func memoryHarness(t *testing.T, host, trustURL string, cloud http.Handler) (commandConfig, *controlFixtures) {
	t.Helper()
	token := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "for:" + r.FormValue("resource"), "refresh_token": "refresh", "expires_in": 3600})
	}
	origin, here, there := "https://"+host, http.NewServeMux(), http.NewServeMux()
	mountDeviceAuth(t, here, origin+"/", func(*http.Request) {}, token)
	mountDeviceAuth(t, there, cloudOrigin+"/", func(*http.Request) {}, token)
	here.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: origin, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: origin + "/", AdminAudience: adminAudience(origin), CLIClientID: "cli-test", TrustURL: trustURL},
		})
	})
	there.HandleFunc("/mcp/cloud", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer for:"+cloudMCP {
			t.Errorf("Authorization at Holon Cloud = %q", got)
		}
		cloud.ServeHTTP(w, r)
	})
	here.Handle(strings.TrimPrefix(cloudOrigin, "https://")+"/", there)
	control := newControlFixtures(t, here)
	control.on(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, protocol.Caller{}) }, protocol.ToolGetIdentity)
	config := commandConfig{Auth: ClientConfig{Origin: origin, ConfigDir: t.TempDir(), HTTPClient: httptest.NewTestServer(t, here).Client()}}
	ok(t, executeCommand(t.Context(), []string{"login", origin}, nil, nil, config))
	return config, control
}

func TestMemory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		type change struct {
			ProjectID string `json:"project_id"`
			AppName   string `json:"app_name"`
			Current   int    `json:"current_gib"`
			GiB       int    `json:"gib"`
		}
		var set []any
		cloud := mcp.NewServer(&mcp.Implementation{Name: "cloud"}, nil)
		mcp.AddTool(cloud, &mcp.Tool{Name: "list_organizations"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			projects := []map[string]string{{"id": "other", "slug": "beta", "domain": "holon.tools"}, {"id": "p1", "slug": "acme", "domain": "holon.tools"}}
			return nil, map[string]any{"organizations": []any{map[string]any{"organization": map[string]string{"id": "o1"}, "projects": projects}}}, nil
		})
		mcp.AddTool(cloud, &mcp.Tool{Name: "list_app_memory"}, func(context.Context, *mcp.CallToolRequest, struct {
			ID string `json:"organization_id"`
		},
		) (*mcp.CallToolResult, any, error) {
			apps := []map[string]any{{"project_id": "other", "app": "chat", "gib": 1}, {"project_id": "p1", "app": "chat", "gib": 2}}
			return nil, map[string]any{"memory": map[string]any{"apps": apps, "included_gib": 1, "max_gib": 4}}, nil
		})
		mcp.AddTool(cloud, &mcp.Tool{Name: "set_app_memory"}, func(_ context.Context, r *mcp.CallToolRequest, in change) (*mcp.CallToolResult, any, error) {
			answer, _ := r.Params.InputResponses["confirm"].(*mcp.ElicitResult)
			switch {
			case in.GiB > in.Current && answer == nil:
				return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"confirm": &mcp.ElicitParams{Message: "Raise chat? This adds $9 a month."}}}, nil, nil
			case answer != nil && answer.Action != "accept":
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "not confirmed"}}}, nil, nil
			}
			set = append(set, in)
			return nil, nil, nil
		})
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return cloud }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
		onCloud, control := memoryHarness(t, "acme.holon.tools", cloudOrigin+"/cloud/", handler)
		control.on(func(w http.ResponseWriter, r *http.Request) {
			assertOrigin(t, r, "dev.acme.holon.tools")
			set = append(set, toolArgs(r)["app"], toolArgs(r)["memory"])
			writeJSON(w, struct{}{})
		}, "set_app_memory")
		control.on(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"items": []protocol.SessionResponse{{Name: "dev-one", Apps: []protocol.App{{Name: "chat"}}}}})
		}, protocol.ToolListSessions)
		elsewhere, _ := memoryHarness(t, "holon.example", "", handler)
		for _, tc := range []struct {
			config           commandConfig
			args, stdin      string
			set              []any
			out, prompt, err string
		}{
			{config: onCloud, args: "set chat 1GiB", set: []any{"chat", "1Gi"}, out: "chat has 1GiB memory in every development session"},
			{config: onCloud, args: "delete gone", set: []any{"gone", nil}, out: "gone has default memory"},
			{config: onCloud, args: "set chat B", err: "the memory is empty"},
			{config: onCloud, args: "set chta 1GiB", err: "app chta is not in any development session"},
			{config: onCloud, args: "set chat 3GiB --env prod", stdin: "y\n", set: []any{change{"p1", "chat", 2, 3}}, out: "chat gets 3 GiB of memory", prompt: "This adds $9 a month. [y/N]"},
			{config: onCloud, args: "set chat 3GiB --env prod", err: "not confirmed", prompt: "This adds $9 a month. [y/N]"},
			{config: onCloud, args: "delete chat --env prod", set: []any{change{"p1", "chat", 2, 1}}, out: "chat gets 1 GiB of memory"},
			{config: onCloud, args: "set chat defaultB --env prod", err: "from 1 to 4 whole GiB"},
			{config: onCloud, args: "set chat 1536MiB --env prod", err: "from 1 to 4 whole GiB"},
			{config: elsewhere, args: "set chat 3GiB --env prod", err: "--set apps.memory.chat=2Gi"},
		} {
			set = nil
			var out, prompt bytes.Buffer
			err := executeCommandWithInput(t.Context(), append([]string{"memory"}, strings.Fields(tc.args)...), strings.NewReader(tc.stdin), &out, &prompt, tc.config)
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("memory %s: err = %v, want %q", tc.args, err, tc.err)
			}
			if !slices.Equal(set, tc.set) || !strings.Contains(out.String(), tc.out) || !strings.Contains(prompt.String(), tc.prompt) {
				t.Errorf("memory %s: set %v, out %q, prompt %q", tc.args, set, out.String(), prompt.String())
			}
		}
	})
}

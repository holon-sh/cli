package installation

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func TestDetachedDevLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		flags     []string
		seconds   int64
		stored    *protocol.AppAccess
		wantError string
	}{
		{name: "ready", flags: []string{"--ttl", "168h"}, seconds: 604800},
		{name: "JSON", flags: []string{"--json", "--ttl", "1s"}, seconds: 1},
		{
			name: "failed named session", flags: []string{"--session", "gentle-otter-482"}, seconds: 86400, wantError: "install hook failed",
			stored: &protocol.AppAccess{Server: &protocol.AccessRule{}},
		},
		{name: "cancelled startup", seconds: 86400, wantError: "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRunHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var deleted atomic.Bool
			created := protocol.SessionResponse{
				Name: "gentle-otter-482", UID: "preview-uid", Revision: "1", Generation: 1, ExpiresAt: "2030-01-02T00:00:00Z",
			}
			access := &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}
			if tc.stored != nil {
				access = tc.stored
				created.Apps = []protocol.App{{Name: "echo", Remote: &protocol.Remote{URL: "https://upstream.example/mcp"}, Access: tc.stored}}
			}
			h.control.Handle([]string{protocol.ToolCreateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
				var request protocol.AppsRequest
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.TTLSeconds == nil || *request.TTLSeconds != tc.seconds ||
					len(request.Apps) != 1 || !reflect.DeepEqual(request.Apps[0].Access, access) {
					t.Errorf("detached request: %#v, %v", request, err)
				}
				created.Apps = request.Apps
				if tc.name == "JSON" {
					created.Apps = append(created.Apps, protocol.App{Name: "agent"})
				}
				installationtest.WriteJSON(w, created)
			})
			h.control.Handle([]string{protocol.ToolGetSession}, map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, _ *http.Request) {
				ready := created
				ready.Endpoints = []protocol.SessionEndpoint{{Name: "echo", URL: "https://preview.example/mcp/echo"}}
				ready.Conditions = []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}}
				switch tc.name {
				case "cancelled startup":
					cancel()
					ready.Conditions = nil
				case "failed named session":
					ready.Operation = &protocol.LifecycleOperation{ID: "install"}
					ready.Lifecycle = &protocol.LifecycleStatus{ID: "install", Phase: "Failed", Message: "install hook failed"}
				}
				installationtest.WriteJSON(w, ready)
			})
			h.control.Handle([]string{protocol.ToolDeleteSession}, map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, r *http.Request) {
				if args := installationtest.ToolArguments(r); args["skipHooks"] != true || args["expectedRevision"] != "1" {
					t.Errorf("cleanup must bypass hooks at the current revision: %v", args)
				}
				deleted.Store(true)
				installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
			})
			h.mux.HandleFunc("HEAD /echo/", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer access-token" {
					w.WriteHeader(http.StatusUnauthorized)
				}
			})
			h.start(t)
			args := []string{"dev", "echo=https://upstream.example/mcp", "--detach"}
			args = append(args, tc.flags...)
			var output bytes.Buffer
			err := executeCommand(ctx, args, &output, nil, h.run)
			switch {
			case tc.wantError != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("failed startup = %v", err)
				}
			case tc.name == "JSON":
				var result struct {
					protocol.SessionResponse
					Pages []protocol.SessionEndpoint
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(output.Bytes(), &result); err != nil {
					t.Fatalf("stdout must contain only JSON: %v, output=%s", err, output.String())
				}
				audience, _ := protocol.SessionAudience(h.server.URL, protocol.ModeDevelopment, "gentle-otter-482")
				if len(result.Endpoints) != 1 || result.Endpoints[0].URL != "https://preview.example/mcp/echo" ||
					!reflect.DeepEqual(result.Pages, []protocol.SessionEndpoint{{Name: "echo", URL: audience + "/echo/"}}) {
					t.Fatalf("detached JSON = %+v", result)
				}
			default:
				if err != nil || !strings.Contains(output.String(), "Expires  2030-01-02T00:00:00Z") {
					t.Fatalf("detached session = %v, output=%s", err, output.String())
				}
			}
			if deleted.Load() != (tc.wantError != "" && tc.name != "failed named session") {
				t.Fatalf("session cleanup: deleted=%v, error=%v", deleted.Load(), err)
			}
		})
	}
}

func TestSessionDelete(t *testing.T) {
	h := newRunHarness(t)
	var deleted atomic.Bool
	h.control.Handle([]string{protocol.ToolGetSession}, map[string]string{"session": "cli-pr-42"}, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, protocol.SessionResponse{Name: "cli-pr-42"})
	})
	h.control.Handle([]string{protocol.ToolDeleteSession}, map[string]string{"session": "cli-pr-42"}, func(w http.ResponseWriter, _ *http.Request) {
		deleted.Store(true)
		installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
	})
	h.control.Handle([]string{protocol.ToolGetSession}, map[string]string{"session": "cli-pr-7"}, http.NotFound)
	h.start(t)
	for _, name := range []string{"cli-pr-42", "cli-pr-7"} {
		if err := executeCommand(t.Context(), []string{"session", "delete", name}, nil, nil, h.run); err != nil {
			t.Fatalf("delete %s = %v", name, err)
		}
	}
	if !deleted.Load() {
		t.Fatal("the installation received no delete for cli-pr-42")
	}
}

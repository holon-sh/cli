package installation

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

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
	if err != nil {
		t.Fatal(err)
	}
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

package installation

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func TestRefusedCredentialFiles(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]error{
		"file permissions": errCredentialUnavailable, "directory permissions": errCredentialUnavailable,
		"symlink": errCredentialUnavailable, "oversized": errCredentialUnavailable, "another issuer": errEndpointChanged,
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			manager := newManager(t, newAuthTestServer(t, nil), t.TempDir())
			seedAdminCredentials(t, manager, oauth2.Token{
				AccessToken: "private-access", RefreshToken: "private-refresh",
				TokenType: "Bearer", Expiry: time.Now().Add(time.Hour),
			})
			path := manager.statePath
			switch kind {
			case "file permissions":
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			case "directory permissions":
				if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(t.TempDir(), "outside")
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				if err := os.WriteFile(path, []byte(strings.Repeat("x", maxCredentialBytes+1)), 0o600); err != nil {
					t.Fatal(err)
				}
			case "another issuer":
				manager.state.OAuth.Issuer = "https://other.example/"
				if err := manager.writeState(manager.state); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := manager.controlToken(t.Context()); !errors.Is(err, want) {
				t.Fatalf("refused credentials: %v, want %v", err, want)
			}
		})
	}
}

func TestAppTokenIsForTheEndpoint(t *testing.T) {
	t.Parallel()
	var refreshes []string
	server := newAuthTestServer(t, func(w http.ResponseWriter, r *http.Request) {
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

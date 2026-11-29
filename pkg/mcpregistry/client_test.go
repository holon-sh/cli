package mcpregistry

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/holon-sh/protocol"
)

func TestFetch(t *testing.T) {
	record := `{"server":{"name":"com.example/analytics","version":"1.0.0","_meta":{"` + PublisherMetadata + `":{"sh.holon":` +
		`{"future":true,"requires":{"search":{"name":"com.example/search","version":"1.0.0","headers":[]}}}}}}}`
	for _, test := range []struct {
		name, body, want string
		status           int
	}{
		{name: "metadata from a newer Holon", body: record, status: 200},
		{name: "wrong identity", body: strings.ReplaceAll(record, "1.0.0", "2.0.0"), status: 200, want: "different server name or version"},
		{name: "oversized descriptor", body: record + strings.Repeat(" ", MaxDescriptorBytes), status: 200, want: "limit"},
		{name: "unavailable", body: record, status: 503, want: "HTTP 503"},
		{name: "redirect off a valid registry", status: 302, want: "must be an HTTPS URL"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://registry.example/")
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			descriptor, err := Fetch(t.Context(), nil, protocol.RegistryRef{Name: "com.example/analytics", Version: "1.0.0", Registry: server.URL})
			if test.want == "" && err == nil && descriptor.Requires["search"].Name == "com.example/search" {
				return
			}
			if test.want == "" || err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q, got %+v, %v", test.want, descriptor, err)
			}
		})
	}
}

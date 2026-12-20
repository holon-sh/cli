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
		name, body string
		status     int
		valid      bool
	}{
		{"metadata from a newer Holon", record, 200, true},
		{"wrong identity", strings.ReplaceAll(record, "1.0.0", "2.0.0"), 200, false},
		{"oversized descriptor", record + strings.Repeat(" ", MaxDescriptorBytes), 200, false},
		{"unavailable", record, 503, false},
		{"redirect off a valid registry", record, 302, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.status == 302 && r.URL.Path != "/ok" {
					w.Header().Set("Location", strings.Replace(server.URL, "http://", "http://user:pass@", 1)+"/ok")
					w.WriteHeader(302)
					return
				}
				if r.URL.Path != "/ok" {
					w.WriteHeader(test.status)
				}
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			descriptor, err := Fetch(t.Context(), nil, protocol.RegistryRef{Name: "com.example/analytics", Version: "1.0.0", Registry: server.URL})
			if (err == nil) != test.valid || test.valid && descriptor.Requires["search"].Name != "com.example/search" {
				t.Fatalf("Fetch = %+v, %v; valid=%t", descriptor, err, test.valid)
			}
		})
	}
}

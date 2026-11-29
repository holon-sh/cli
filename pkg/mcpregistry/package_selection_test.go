package mcpregistry

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/holon-sh/protocol"
)

func BenchmarkSelectPackage(b *testing.B) {
	for _, size := range []int{32, 256, 2048} {
		d := &Descriptor{
			Name:     "com.example/registry-benchmark",
			Version:  "1.0.0",
			Packages: make([]Package, size),
			Remotes:  make([]Transport, size),
		}
		urls := make([]string, size/2)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://mcp-%04d.example/mcp", i)
		}
		for i := range size {
			d.Packages[i] = Package{
				RegistryType: "oci",
				Identifier:   fmt.Sprintf("ghcr.io/example/app-%04d:1.0.0", i),
				Transport:    Transport{Type: "stdio"},
			}
			d.Remotes[i] = Transport{Type: "streamable-http", URL: urls[i/2]}
		}
		data, err := json.Marshal(d)
		if err != nil {
			b.Fatal(err)
		}
		if len(data) > MaxDescriptorBytes {
			b.Fatalf("descriptor has %d bytes, limit is %d", len(data), MaxDescriptorBytes)
		}
		last := d.Packages[size-1]
		for _, test := range []struct {
			name      string
			selection protocol.PackageSelection
			want      Package
			wantErr   string
		}{
			{name: "match", selection: protocol.PackageSelection{RegistryType: "oci", Identifier: last.Identifier}, want: last},
			{
				name:      "no-match",
				selection: protocol.PackageSelection{RegistryType: "oci", Identifier: "ghcr.io/example/missing:1.0.0"},
				wantErr:   "server publishes no matching OCI, npm or PyPI package; for its remote endpoint, declare the app with remote.url " + strings.Join(urls, " or "),
			},
			{name: "ambiguous", wantErr: "ambiguous package; select one with registry.package and its published identifier"},
		} {
			b.Run(fmt.Sprintf("%s/%d", test.name, size), func(b *testing.B) {
				b.Run("select", func(b *testing.B) {
					b.ReportAllocs()
					var got Package
					var err error
					for b.Loop() {
						got, err = SelectPackage(d, test.selection)
					}
					checkPackageSelection(b, got, err, test.want, test.wantErr)
				})
				b.Run("parse-and-select", func(b *testing.B) {
					b.ReportAllocs()
					var got Package
					var err error
					for b.Loop() {
						parsed, parseErr := ParseDescriptor(data)
						if parseErr != nil {
							b.Fatal(parseErr)
						}
						got, err = SelectPackage(parsed, test.selection)
					}
					checkPackageSelection(b, got, err, test.want, test.wantErr)
				})
			})
		}
	}
}

func checkPackageSelection(b *testing.B, got Package, err error, want Package, wantErr string) {
	b.Helper()
	var message string
	if err != nil {
		message = err.Error()
	}
	if (err != nil) != (wantErr != "") || message != wantErr {
		b.Fatalf("error = %v, want %q", err, wantErr)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		b.Fatalf("package (-want +got):\n%s", diff)
	}
}

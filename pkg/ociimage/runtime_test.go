package ociimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"slices"
	"sync"
	"testing"
	"testing/fstest"

	mcpbridge "github.com/holon-sh/mcp-bridge/http"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content/memory"
)

func TestAdaptRuntimeEntrypoints(t *testing.T) {
	t.Parallel()
	const origin = "https://apps.example"
	launcher := []string{BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion, "--allow-origin", origin, "--"}

	var bridgeBuf, layerBuf bytes.Buffer
	gz := gzip.NewWriter(&bridgeBuf)
	for _, item := range []struct {
		tw   *tar.Writer
		name string
		mode int64
		body string
	}{
		{tar.NewWriter(gz), "mcp-bridge", 0o755, "#!/bin/sh\n"},
		{tar.NewWriter(&layerBuf), "app/server.js", 0o644, "ok"},
	} {
		_ = item.tw.WriteHeader(&tar.Header{Name: item.name, Mode: item.mode, Size: int64(len(item.body))})
		_, _ = item.tw.Write([]byte(item.body))
		_ = item.tw.Close()
	}
	_ = gz.Close()
	bridges := fstest.MapFS{"linux-amd64.tar.gz": &fstest.MapFile{Data: bridgeBuf.Bytes()}}
	layerDesc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: digest.FromBytes(layerBuf.Bytes()), Size: int64(layerBuf.Len())}

	for _, tc := range []struct {
		name                     string
		ep, cmd, wantEP, wantCmd []string
		wantErr                  bool
	}{
		{"tini-static", []string{"/usr/bin/tini-static", "-s", "-g", "--"}, []string{"node", "server.js"}, launcher, []string{"node", "server.js"}, false},
		{"tini wrapping entrypoint", []string{"tini", "-sge", "143", "--", "/app/server"}, []string{"--stdio"}, append(slices.Clone(launcher), "/app/server"), []string{"--stdio"}, false},
		{"flags crossing into cmd", []string{"tini", "-p"}, []string{"SIGTERM", "--", "python3", "app.py"}, launcher, []string{"python3", "app.py"}, false},
		{"attached flag value", []string{"tini", "-ge143"}, []string{"--", "node", "server.js"}, launcher, []string{"node", "server.js"}, false},
		{"plain executable", []string{"node", "server.js"}, []string{"--flag"}, append(slices.Clone(launcher), "node", "server.js"), []string{"--flag"}, false},
		{"bare tini rejected", []string{"/usr/bin/tini-static", "-s", "-g", "--"}, nil, nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := memory.New()
			if err := store.Push(t.Context(), layerDesc, bytes.NewReader(layerBuf.Bytes())); err != nil {
				t.Fatal(err)
			}
			img := &Image{
				Image:          ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"}, RootFS: ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layerDesc.Digest}}, History: []ocispec.History{{CreatedBy: "base"}}},
				Config:         &ImageConfig{ImageConfig: ocispec.ImageConfig{Entrypoint: slices.Clone(tc.ep), Cmd: slices.Clone(tc.cmd)}},
				Layers:         []ocispec.Descriptor{layerDesc},
				layerMediaType: ocispec.MediaTypeImageLayerGzip,
			}
			var checked sync.Map
			err := AdaptRuntime(t.Context(), store, img, AdaptOptions{Origin: origin, Source: "registry.example/app@" + layerDesc.Digest.String(), CheckedLayers: &checked, Bridges: bridges})
			if (err != nil) != tc.wantErr {
				t.Fatalf("AdaptRuntime err = %v, wantErr = %t", err, tc.wantErr)
			}
			if !tc.wantErr && (!slices.Equal(img.Config.Entrypoint, tc.wantEP) || !slices.Equal(img.Config.Cmd, tc.wantCmd)) {
				t.Errorf("got (%q, %q), want (%q, %q)", img.Config.Entrypoint, img.Config.Cmd, tc.wantEP, tc.wantCmd)
			}
		})
	}
}

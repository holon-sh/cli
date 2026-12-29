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

func testBridgeFS(t *testing.T) fstest.MapFS {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	payload := []byte("#!/bin/sh\n")
	if err := tw.WriteHeader(&tar.Header{Name: "mcp-bridge", Mode: 0o755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{"linux-amd64.tar.gz": &fstest.MapFile{Data: buf.Bytes()}}
}

func TestAdaptRuntimeEntrypoints(t *testing.T) {
	t.Parallel()
	const origin = "https://apps.example"
	launcher := []string{BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion, "--allow-origin", origin, "--"}
	bridges := testBridgeFS(t)

	for _, tc := range []struct {
		name           string
		entrypoint     []string
		cmd            []string
		wantEntrypoint []string
		wantCmd        []string
		wantErr        bool
	}{
		{
			name:           "tini-static with subreaper and process group",
			entrypoint:     []string{"/usr/bin/tini-static", "-s", "-g", "--"},
			cmd:            []string{"node", "server.js"},
			wantEntrypoint: launcher,
			wantCmd:        []string{"node", "server.js"},
		},
		{
			name:           "tini without subreaper",
			entrypoint:     []string{"tini", "-g", "--"},
			cmd:            []string{"python3", "server.py"},
			wantEntrypoint: launcher,
			wantCmd:        []string{"python3", "server.py"},
		},
		{
			name:           "tini-static wrapping command in entrypoint",
			entrypoint:     []string{"/usr/bin/tini-static", "-s", "-g", "-e", "143", "--", "/app/server"},
			cmd:            []string{"--stdio"},
			wantEntrypoint: append(slices.Clone(launcher), "/app/server"),
			wantCmd:        []string{"--stdio"},
		},
		{
			name:           "tini with grouped flags and option argument",
			entrypoint:     []string{"tini", "-sge", "143", "--", "node"},
			cmd:            []string{"server.js"},
			wantEntrypoint: append(slices.Clone(launcher), "node"),
			wantCmd:        []string{"server.js"},
		},
		{
			name:           "tini with inline option argument and separator in cmd",
			entrypoint:     []string{"tini", "-ge143"},
			cmd:            []string{"--", "node", "server.js"},
			wantEntrypoint: launcher,
			wantCmd:        []string{"node", "server.js"},
		},
		{
			name:           "tini option argument spilling into cmd",
			entrypoint:     []string{"tini", "-p"},
			cmd:            []string{"SIGTERM", "--", "python3", "app.py"},
			wantEntrypoint: launcher,
			wantCmd:        []string{"python3", "app.py"},
		},
		{
			name:           "plain executable entrypoint",
			entrypoint:     []string{"node", "server.js"},
			cmd:            []string{"--flag"},
			wantEntrypoint: append(slices.Clone(launcher), "node", "server.js"),
			wantCmd:        []string{"--flag"},
		},
		{
			name:       "bare tini-static without command is rejected",
			entrypoint: []string{"/usr/bin/tini-static", "-s", "-g", "--"},
			wantErr:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := memory.New()
			layerData := []byte{}
			var layerBuf bytes.Buffer
			tw := tar.NewWriter(&layerBuf)
			if err := tw.WriteHeader(&tar.Header{Name: "app/server.js", Mode: 0o644, Size: 2}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("ok")); err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			layerData = layerBuf.Bytes()
			layerDesc := ocispec.Descriptor{
				MediaType: ocispec.MediaTypeImageLayer,
				Digest:    digest.FromBytes(layerData),
				Size:      int64(len(layerData)),
			}
			if err := store.Push(t.Context(), layerDesc, bytes.NewReader(layerData)); err != nil {
				t.Fatal(err)
			}

			img := &Image{
				Image: ocispec.Image{
					Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"},
					RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layerDesc.Digest}},
					History:  []ocispec.History{{CreatedBy: "base"}},
				},
				Config: &ImageConfig{
					ImageConfig: ocispec.ImageConfig{
						Entrypoint: slices.Clone(tc.entrypoint),
						Cmd:        slices.Clone(tc.cmd),
					},
				},
				Layers:         []ocispec.Descriptor{layerDesc},
				layerMediaType: ocispec.MediaTypeImageLayerGzip,
			}

			var checked sync.Map
			err := AdaptRuntime(t.Context(), store, img, AdaptOptions{
				Origin:        origin,
				Source:        "registry.example/app@sha256:0000000000000000000000000000000000000000000000000000000000000000",
				CheckedLayers: &checked,
				Bridges:       bridges,
			})
			if tc.wantErr {
				if err == nil {
					t.Fatal("AdaptRuntime succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("AdaptRuntime: %v", err)
			}
			if !slices.Equal(img.Config.Entrypoint, tc.wantEntrypoint) {
				t.Errorf("Entrypoint = %q, want %q", img.Config.Entrypoint, tc.wantEntrypoint)
			}
			if !slices.Equal(img.Config.Cmd, tc.wantCmd) {
				t.Errorf("Cmd = %q, want %q", img.Config.Cmd, tc.wantCmd)
			}
		})
	}
}

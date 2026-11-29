package ociimage

import (
	"encoding/json"
	"fmt"
	"testing"

	mcpbridge "github.com/holon-sh/mcp-bridge/http"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content/memory"
)

func BenchmarkRuntimeCommand(b *testing.B) {
	entrypoint := []string{"/server", "stdio"}
	for _, size := range []int{4, 64, 1024, 8192} {
		b.Run(fmt.Sprintf("args=%d", size), func(b *testing.B) {
			cmd := make([]string, size-len(entrypoint))
			for i := range cmd {
				cmd[i] = fmt.Sprintf("--arg=%d", i)
			}

			b.Run("Probe", func(b *testing.B) {
				b.ReportAllocs()
				var got string
				for b.Loop() {
					got = firstRuntimeArg(entrypoint, cmd)
				}
				if got != "/server" {
					b.Fatalf("first argument = %q, want /server", got)
				}
			})
			b.Run("AdaptRuntime", func(b *testing.B) {
				options := AdaptOptions{
					Origin:  "https://holon.example",
					Source:  "example/server",
					Bridges: Bridges{"arm64": bridgeLayer([]byte("bridge payload"))},
				}
				launcher := []string{
					BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion,
					"--allow-origin", options.Origin, "--", "/server", "stdio",
				}
				wantEntrypoint, _ := json.Marshal(launcher)
				wantCmd, _ := json.Marshal(cmd)
				ctx := b.Context()
				b.ReportAllocs()
				var image Image
				for b.Loop() {
					image = Image{
						OS:             "linux",
						Architecture:   "arm64",
						Config:         ocispec.ImageConfig{Entrypoint: entrypoint, Cmd: cmd},
						RootFS:         ocispec.RootFS{Type: "layers"},
						Runtime:        make(map[string]json.RawMessage),
						layerMediaType: ocispec.MediaTypeImageLayerGzip,
					}
					if err := AdaptRuntime(ctx, memory.New(), &image, options); err != nil {
						b.Fatal(err)
					}
				}
				if string(image.Runtime["Entrypoint"]) != string(wantEntrypoint) {
					b.Fatal("serialized entrypoint differs from expected arguments")
				}
				if string(image.Runtime["Cmd"]) != string(wantCmd) {
					b.Fatal("serialized command differs from expected arguments")
				}
			})
		})
	}
}

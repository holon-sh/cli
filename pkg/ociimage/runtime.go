package ociimage

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"

	mcpbridge "github.com/holon-sh/mcp-bridge/http"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

type bridgeDigests struct{ diffID, binary digest.Digest }

var cachedBridges sync.Map

type AdaptOptions struct {
	Origin, Source string
	CheckedLayers  *sync.Map
	Bridges        fs.FS
}

func bridgeLayerDigests(layer digest.Digest, data []byte) (bridgeDigests, error) {
	if cached, ok := cachedBridges.Load(layer); ok {
		return cached.(bridgeDigests), nil
	}
	zipper, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return bridgeDigests{}, err
	}
	defer zipper.Close()
	diffID, binary := digest.Canonical.Digester(), digest.Canonical.Digester()
	tee := io.TeeReader(zipper, diffID.Hash())
	archive := tar.NewReader(tee)
	if _, err := archive.Next(); err != nil {
		return bridgeDigests{}, err
	}
	if _, err := io.Copy(binary.Hash(), archive); err != nil {
		return bridgeDigests{}, err
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return bridgeDigests{}, err
	}
	digests := bridgeDigests{diffID: diffID.Digest(), binary: binary.Digest()}
	cachedBridges.Store(layer, digests)
	return digests, nil
}

func AdaptRuntime(ctx context.Context, repository oras.Target, image *Image, options AdaptOptions) error {
	if image.OS != "linux" || image.platform != nil && image.platform.Architecture != image.Architecture {
		return errors.New("stdio image platform does not match Linux image configuration")
	}
	data, err := fs.ReadFile(options.Bridges, "linux-"+image.Architecture+".tar.gz")
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("unsupported bridge architecture %q", image.Architecture)
	}
	layer := content.NewDescriptorFromBytes(image.layerMediaType, data)
	var payload bridgeDigests
	if err == nil {
		payload, err = bridgeLayerDigests(layer.Digest, data)
	}
	if err != nil {
		return err
	}
	for _, existing := range image.Layers {
		if err := checkLayer(ctx, repository, options.CheckedLayers, existing); err != nil {
			return err
		}
	}
	if image.Config == nil {
		return errors.New("image has no runtime configuration")
	}
	entrypoint, cmd := stripTiniCommand(image.Config.Entrypoint, image.Config.Cmd)
	if args := slices.Concat(entrypoint, cmd); len(args) == 0 || args[0] == "" {
		return errors.New("stdio image has no executable entrypoint or command")
	}
	launcher := []string{BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion, "--allow-origin", options.Origin, "--"}
	image.Config.Entrypoint = append(launcher, entrypoint...)
	image.Config.Cmd = cmd
	image.Config.StopSignal = "SIGTERM"
	if image.Config.Labels == nil {
		image.Config.Labels = map[string]string{}
	}
	image.Config.Labels["sh.holon.bridge.runtime"], image.Config.Labels["sh.holon.bridge.source"] = payload.binary.String(), options.Source
	exists, err := repository.Exists(ctx, layer)
	if err == nil && !exists {
		err = repository.Push(ctx, layer, bytes.NewReader(data))
	}
	if err != nil {
		return err
	}
	if image.RootFS.Type != "layers" || len(image.RootFS.DiffIDs) != len(image.Layers) {
		return errors.New("image rootfs does not match its layers")
	}
	image.AppendLayer(layer, payload.diffID, "holon stdio bridge")
	return nil
}

// stripTiniCommand removes a leading tini or tini-static init wrapper and its
// getopt options across Entrypoint and Cmd so /mcp-bridge runs the stdio server
// directly as PID 1 without non-PID-1 tini warnings or leftover wrapper flags.
func stripTiniCommand(entrypoint, cmd []string) ([]string, []string) {
	if len(entrypoint) == 0 {
		return nil, cmd
	}
	switch path.Base(entrypoint[0]) {
	case "tini", "tini-static":
	default:
		return entrypoint, cmd
	}
	combined := slices.Concat(entrypoint, cmd)
	i := 1
	for i < len(combined) {
		arg := combined[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			i++
			continue
		}
		consumedNext := false
		for j := 1; j < len(arg); j++ {
			if arg[j] == 'e' || arg[j] == 'p' {
				if j+1 == len(arg) {
					i += 2
					consumedNext = true
				}
				break
			}
		}
		if !consumedNext {
			i++
		}
	}
	if i >= len(combined) {
		return nil, nil
	}
	if i <= len(entrypoint) {
		return entrypoint[i:], cmd
	}
	return nil, cmd[i-len(entrypoint):]
}

func checkLayer(ctx context.Context, repository oras.Target, checkedLayers *sync.Map, descriptor ocispec.Descriptor) error {
	key := struct {
		digest    digest.Digest
		size      int64
		mediaType string
	}{descriptor.Digest, descriptor.Size, descriptor.MediaType}
	if _, ok := checkedLayers.Load(key); ok {
		return ctx.Err()
	}
	stream, err := repository.Fetch(ctx, descriptor)
	if err != nil {
		return err
	}
	defer stream.Close()
	verified := content.NewVerifyReader(stream, descriptor)
	var reader io.Reader = verified
	switch descriptor.MediaType {
	case ocispec.MediaTypeImageLayerGzip, dockerLayerGzip:
		zipper, err := gzip.NewReader(verified)
		if err != nil {
			return err
		}
		defer zipper.Close()
		reader = zipper
	case ocispec.MediaTypeImageLayerZstd:
		zipper, err := zstd.NewReader(verified, zstd.WithDecoderMaxMemory(64<<20))
		if err != nil {
			return err
		}
		defer zipper.Close()
		reader = zipper
	case ocispec.MediaTypeImageLayer:
	default:
		return fmt.Errorf("unsupported stdio image layer %q", descriptor.MediaType)
	}
	archive, reserved := tar.NewReader(reader), strings.TrimPrefix(BridgePath, "/")
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(path.Clean("/"+header.Name), "/")
		if first, _, _ := strings.Cut(name, "/"); first == reserved || name == ".wh."+reserved {
			return fmt.Errorf("image uses reserved path %s", BridgePath)
		}
	}
	if _, err := io.Copy(io.Discard, io.MultiReader(reader, verified)); err != nil {
		return err
	}
	if err := cmp.Or(verified.Verify(), ctx.Err()); err != nil {
		return err
	}
	checkedLayers.Store(key, struct{}{})
	return nil
}

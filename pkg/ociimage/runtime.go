package ociimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/containerd/containerd/v2/core/images"
	mcpbridge "github.com/holon-sh/mcp-bridge/http"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

type bridgeDigests struct{ diffID, binary digest.Digest }

var cachedBridges sync.Map

// WriteBridges writes each linux-<architecture> mcp-bridge executable in binaries into dir as the image layer AdaptOptions.Bridges reads.
func WriteBridges(dir string, binaries fs.FS) error {
	names, err := fs.Glob(binaries, "linux-*")
	if err != nil {
		return err
	}
	for _, name := range names {
		executable, err := fs.ReadFile(binaries, name)
		if err != nil {
			return err
		}
		var compressed bytes.Buffer
		zipper := gzip.NewWriter(&compressed)
		writer := tar.NewWriter(zipper)
		_ = writer.WriteHeader(&tar.Header{Name: strings.TrimPrefix(BridgePath, "/"), Mode: 0o755, Size: int64(len(executable)), Typeflag: tar.TypeReg})
		_, _ = writer.Write(executable)
		_ = errors.Join(writer.Close(), zipper.Close())
		if err := os.WriteFile(filepath.Join(dir, name+".tar.gz"), compressed.Bytes(), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func bridgeLayerDigests(layerDigest digest.Digest, data []byte) (bridgeDigests, error) {
	if cached, ok := cachedBridges.Load(layerDigest); ok {
		return cached.(bridgeDigests), nil
	}
	zipper, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return bridgeDigests{}, err
	}
	defer zipper.Close()
	raw, err := io.ReadAll(zipper)
	if err != nil {
		return bridgeDigests{}, err
	}
	archive := tar.NewReader(bytes.NewReader(raw))
	if _, err := archive.Next(); err != nil {
		return bridgeDigests{}, err
	}
	binary, err := io.ReadAll(archive)
	if err != nil {
		return bridgeDigests{}, err
	}
	digests := bridgeDigests{diffID: digest.FromBytes(raw), binary: digest.FromBytes(binary)}
	cachedBridges.Store(layerDigest, digests)
	return digests, nil
}

type AdaptOptions struct {
	Origin, Source string
	CheckedLayers  *sync.Map
	Bridges        fs.FS
}

// AdaptRuntime starts a stdio image's entrypoint and command under mcp-bridge, which serves them over HTTP on port 3000.
func AdaptRuntime(ctx context.Context, repository oras.Target, image *Image, options AdaptOptions) error {
	if image.OS != "linux" || image.platform != nil && image.platform.Architecture != image.Architecture {
		return errors.New("stdio image platform does not match Linux image configuration")
	}
	data, err := fs.ReadFile(options.Bridges, "linux-"+image.Architecture+".tar.gz")
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("unsupported bridge architecture %q", image.Architecture)
	}
	if err != nil {
		return err
	}
	layer := content.NewDescriptorFromBytes(image.layerMediaType, data)
	digests, err := bridgeLayerDigests(layer.Digest, data)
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
	if cmd := slices.Concat(image.Config.Entrypoint, image.Config.Cmd); len(cmd) == 0 || cmd[0] == "" {
		return errors.New("stdio image has no executable entrypoint or command")
	}
	launcher := []string{BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion, "--allow-origin", options.Origin, "--"}
	image.Config.Entrypoint, image.Config.StopSignal = append(launcher, image.Config.Entrypoint...), "SIGTERM"
	labels := maps.Clone(image.Config.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels["sh.holon.bridge.runtime"], labels["sh.holon.bridge.source"] = digests.binary.String(), options.Source
	image.Config.Labels = labels
	if exists, err := repository.Exists(ctx, layer); err != nil {
		return err
	} else if !exists {
		if err := repository.Push(ctx, layer, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	if image.RootFS.Type != "layers" || len(image.RootFS.DiffIDs) != len(image.Layers) {
		return errors.New("image rootfs does not match its layers")
	}
	image.AppendLayer(layer, digests.diffID, "holon stdio bridge")
	return nil
}

func checkLayer(ctx context.Context, repository oras.Target, checkedLayers *sync.Map, descriptor ocispec.Descriptor) error {
	key := struct {
		Digest    digest.Digest
		Size      int64
		MediaType string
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
	case ocispec.MediaTypeImageLayerGzip, images.MediaTypeDockerSchema2LayerGzip:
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
	if err := errors.Join(verified.Verify(), ctx.Err()); err != nil {
		return err
	}
	checkedLayers.Store(key, struct{}{})
	return nil
}

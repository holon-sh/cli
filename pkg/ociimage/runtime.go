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
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	mcpbridge "github.com/holon-sh/mcp-bridge/http"
	"github.com/klauspost/compress/zstd"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

type bridgeInfo struct {
	diffID, binary digest.Digest
}

var bridgeCache sync.Map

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
		_ = writer.Close()
		_ = zipper.Close()
		if err := os.WriteFile(filepath.Join(dir, name+".tar.gz"), compressed.Bytes(), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func readBridge(bridges fs.FS, arch string) ([]byte, ocispec.Descriptor, bridgeInfo, error) {
	data, err := fs.ReadFile(bridges, "linux-"+arch+".tar.gz")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ocispec.Descriptor{}, bridgeInfo{}, fmt.Errorf("unsupported bridge architecture %q", arch)
	}
	if err != nil {
		return nil, ocispec.Descriptor{}, bridgeInfo{}, err
	}
	layer := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayerGzip, data)
	if cached, ok := bridgeCache.Load(layer.Digest); ok {
		return data, layer, cached.(bridgeInfo), nil
	}
	zipper, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, ocispec.Descriptor{}, bridgeInfo{}, err
	}
	defer zipper.Close()
	diffID, binary := digest.Canonical.Digester(), digest.Canonical.Digester()
	tee := io.TeeReader(zipper, diffID.Hash())
	archive := tar.NewReader(tee)
	if _, err := archive.Next(); err != nil {
		return nil, ocispec.Descriptor{}, bridgeInfo{}, err
	}
	if _, err := io.Copy(binary.Hash(), archive); err != nil {
		return nil, ocispec.Descriptor{}, bridgeInfo{}, err
	}
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return nil, ocispec.Descriptor{}, bridgeInfo{}, err
	}
	info := bridgeInfo{diffID: diffID.Digest(), binary: binary.Digest()}
	bridgeCache.Store(layer.Digest, info)
	return data, layer, info, nil
}

type AdaptOptions struct {
	Origin        string
	Source        string
	CheckedLayers *sync.Map
	Bridges       fs.FS
}

// AdaptRuntime starts a stdio image's entrypoint and command under mcp-bridge, which serves them over HTTP on port 3000.
func AdaptRuntime(ctx context.Context, repository oras.Target, image *Image, options AdaptOptions) error {
	if image.OS != "linux" || image.platform != nil && image.platform.Architecture != image.Architecture {
		return errors.New("stdio image platform does not match Linux image configuration")
	}
	data, layer, info, err := readBridge(options.Bridges, image.Architecture)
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
	if len(image.Config.Entrypoint) == 0 && len(image.Config.Cmd) == 0 {
		return errors.New("stdio image has no executable entrypoint or command")
	}
	launcher := []string{BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion, "--allow-origin", options.Origin, "--"}
	image.Config.Entrypoint = append(launcher, image.Config.Entrypoint...)
	image.Config.StopSignal = "SIGTERM"
	if image.Config.Labels == nil {
		image.Config.Labels = map[string]string{}
	}
	image.Config.Labels["sh.holon.bridge.runtime"], image.Config.Labels["sh.holon.bridge.source"] = info.binary.String(), options.Source
	layer.MediaType = image.layerMediaType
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
	image.AppendLayer(layer, info.diffID, "holon stdio bridge")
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
	if err := errors.Join(verified.Verify(), ctx.Err()); err != nil {
		return err
	}
	checkedLayers.Store(key, struct{}{})
	return nil
}

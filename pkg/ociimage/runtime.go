package ociimage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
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

type bridge struct {
	Layer  ocispec.Descriptor `json:"layer"`
	DiffID digest.Digest      `json:"diffID"`
	Binary digest.Digest      `json:"binary"`
}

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
		diffID := digest.Canonical.Digester()
		writer := tar.NewWriter(io.MultiWriter(zipper, diffID.Hash()))
		header := &tar.Header{Name: strings.TrimPrefix(BridgePath, "/"), Mode: 0o755, Size: int64(len(executable)), Typeflag: tar.TypeReg}
		_ = writer.WriteHeader(header)
		_, _ = writer.Write(executable)
		_ = writer.Close()
		_ = zipper.Close()
		metadata, _ := json.Marshal(bridge{Layer: content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayerGzip, compressed.Bytes()), DiffID: diffID.Digest(), Binary: digest.FromBytes(executable)})
		path := filepath.Join(dir, name)
		if err := errors.Join(os.WriteFile(path+".tar.gz", compressed.Bytes(), 0o644), os.WriteFile(path+".json", metadata, 0o644)); err != nil {
			return err
		}
	}
	return nil
}

type AdaptOptions struct {
	Origin        string
	Source        string
	CheckedLayers *sync.Map
	Bridges       fs.FS
}

func AdaptImage(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, options AdaptOptions) (ocispec.Descriptor, error) {
	return Rewrite(ctx, repository, descriptor, func(image *Image) error {
		return AdaptRuntime(ctx, repository, image, options)
	})
}

// AdaptRuntime starts a stdio image's entrypoint and command under mcp-bridge, which serves them over HTTP on port 3000.
func AdaptRuntime(ctx context.Context, repository oras.Target, image *Image, options AdaptOptions) error {
	if image.OS != "linux" || image.platform != nil && image.platform.Architecture != image.Architecture {
		return errors.New("stdio image platform does not match Linux image configuration")
	}
	name := "linux-" + image.Architecture
	metadata, err := fs.ReadFile(options.Bridges, name+".json")
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("unsupported bridge architecture %q", image.Architecture)
	}
	if err != nil {
		return err
	}
	var payload bridge
	if err := json.Unmarshal(metadata, &payload); err != nil {
		return err
	}
	for _, layer := range image.Layers {
		if err := checkLayer(ctx, repository, options.CheckedLayers, layer); err != nil {
			return err
		}
	}
	if image.Runtime == nil {
		return errors.New("image has no runtime configuration")
	}
	launcher := []string{
		BridgePath, "serve", "--listen", ":3000", "--protocol-version", mcpbridge.ProtocolVersion, "--allow-origin", options.Origin, "--",
	}
	var executable string
	for _, args := range [][]string{image.Config.Entrypoint, image.Config.Cmd} {
		if len(args) != 0 {
			executable = args[0]
			break
		}
	}
	if executable == "" {
		return errors.New("stdio image has no executable entrypoint or command")
	}
	image.Runtime["Entrypoint"], _ = json.Marshal(append(launcher, image.Config.Entrypoint...))
	image.Runtime["Cmd"], _ = json.Marshal(image.Config.Cmd)
	image.Runtime["StopSignal"] = json.RawMessage(`"SIGTERM"`)
	labels := map[string]string{}
	maps.Copy(labels, image.Config.Labels)
	labels["sh.holon.bridge.runtime"], labels["sh.holon.bridge.source"] = payload.Binary.String(), options.Source
	image.Runtime["Labels"], _ = json.Marshal(labels)
	layer := payload.Layer
	layer.MediaType = image.layerMediaType
	exists, err := repository.Exists(ctx, layer)
	if err != nil {
		return err
	}
	if !exists {
		data, err := fs.ReadFile(options.Bridges, name+".tar.gz")
		if err != nil {
			return err
		}
		if err := repository.Push(ctx, layer, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	if image.RootFS.Type != "layers" || len(image.RootFS.DiffIDs) != len(image.Layers)+len(image.appended) {
		return errors.New("image rootfs does not match its layers")
	}
	image.AppendLayer(layer, payload.DiffID, "holon stdio bridge")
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
	archive := tar.NewReader(reader)
	reserved := strings.TrimPrefix(BridgePath, "/")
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
	if err := verified.Verify(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	checkedLayers.Store(key, struct{}{})
	return nil
}

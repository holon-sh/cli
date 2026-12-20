package ociimage

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

const (
	BridgePath        = "/mcp-bridge"
	DigestAnnotation  = "sh.holon.contract.digest"
	ContractMediaType = "application/vnd.holon.mcp-contract.v1+json"
)

type Image struct {
	OS             string                     `json:"os"`
	Architecture   string                     `json:"architecture"`
	Config         ocispec.ImageConfig        `json:"config"`
	RootFS         ocispec.RootFS             `json:"rootfs"`
	History        []ocispec.History          `json:"history"`
	Layers         []ocispec.Descriptor       `json:"-"`
	Runtime        map[string]json.RawMessage `json:"-"`
	appended       []ocispec.Descriptor
	platform       *ocispec.Platform
	layerMediaType string
}

func (image *Image) AppendLayer(layer ocispec.Descriptor, diffID digest.Digest, createdBy string) {
	image.appended = append(image.appended, layer)
	image.RootFS.DiffIDs = append(image.RootFS.DiffIDs, diffID)
	if len(image.History) != 0 {
		image.History = append(image.History, ocispec.History{CreatedBy: createdBy})
	}
}

func FetchJSON(ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor, value any) error {
	if descriptor.Size <= 0 || descriptor.Size > 4<<20 {
		return errors.New("invalid image metadata size")
	}
	data, err := content.FetchAll(ctx, source, descriptor)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

func Parse(image string) (reference.Named, error) {
	named, err := reference.ParseNamed(image)
	if err != nil {
		return nil, errors.New("package identifier must use an explicit OCI registry")
	}
	switch named := named.(type) {
	case reference.Digested:
		if named.Digest().Algorithm() != digest.SHA256 {
			return nil, errors.New("package image requires a SHA-256 digest")
		}
	case reference.Tagged:
	default:
		return nil, errors.New("package image requires an explicit tag or digest")
	}
	return named, nil
}

func SupportedPlatform(platform ocispec.Platform) bool {
	return platform.OS == "linux" && slices.Contains([]string{"amd64", "arm64"}, platform.Architecture)
}

func Copy(ctx context.Context, source oras.ReadOnlyTarget, destination oras.Target, image string, required ...string) (ocispec.Descriptor, error) {
	descriptor, err := source.Resolve(ctx, image)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("resolve source image: %w", err)
	}
	if descriptor.Digest.Validate() != nil || descriptor.Digest.Algorithm() != digest.SHA256 {
		return ocispec.Descriptor{}, errors.New("source image did not resolve to SHA-256")
	}
	var document map[string]json.RawMessage
	var children, selected []ocispec.Descriptor
	switch {
	case images.IsIndexType(descriptor.MediaType):
		if err := FetchJSON(ctx, source, descriptor, &document); err != nil {
			return ocispec.Descriptor{}, err
		}
		if err := json.Unmarshal(document["manifests"], &children); err != nil {
			return ocispec.Descriptor{}, err
		}
	case images.IsManifestType(descriptor.MediaType):
		var manifest ocispec.Manifest
		if err := FetchJSON(ctx, source, descriptor, &manifest); err != nil {
			return ocispec.Descriptor{}, err
		}
		var config ocispec.Image
		if err := FetchJSON(ctx, source, manifest.Config, &config); err != nil {
			return ocispec.Descriptor{}, err
		}
		child := descriptor
		child.Platform = &config.Platform
		children = []ocispec.Descriptor{child}
	default:
		return ocispec.Descriptor{}, fmt.Errorf("unsupported image manifest %q", descriptor.MediaType)
	}
	architectures := map[string]bool{}
	for _, child := range children {
		switch {
		case child.ArtifactType == ContractMediaType:
		case child.ArtifactType == "" && child.Platform != nil && SupportedPlatform(*child.Platform):
			if architectures[child.Platform.Architecture] {
				return ocispec.Descriptor{}, errors.New("duplicate image architecture")
			}
			architectures[child.Platform.Architecture] = true
			if len(required) != 0 && !slices.Contains(required, child.Platform.Architecture) {
				continue
			}
		default:
			continue
		}
		selected = append(selected, child)
	}
	if len(architectures) == 0 {
		return ocispec.Descriptor{}, errors.New("unsupported image architecture; requires Linux amd64 or arm64")
	}
	for _, architecture := range required {
		if !architectures[architecture] {
			return ocispec.Descriptor{}, fmt.Errorf("image does not provide the installation's linux/%s architecture", architecture)
		}
	}
	copyGraph := func(d ocispec.Descriptor) error {
		if err := oras.CopyGraph(ctx, source, destination, d, oras.DefaultCopyGraphOptions); err != nil {
			return fmt.Errorf("copy image into selected registry: %w", err)
		}
		return nil
	}
	if len(selected) == len(children) {
		return descriptor, copyGraph(descriptor)
	}
	for _, child := range selected {
		if err := copyGraph(child); err != nil {
			return ocispec.Descriptor{}, err
		}
	}
	document["manifests"], _ = json.Marshal(selected)
	data, _ := json.Marshal(document)
	return oras.PushBytes(ctx, destination, descriptor.MediaType, data)
}

func Rewrite(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, transform func(*Image) error) (ocispec.Descriptor, error) {
	return rewrite(ctx, repository, descriptor, nil, transform)
}

func rewrite(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, platform *ocispec.Platform, transform func(*Image) error) (ocispec.Descriptor, error) {
	var document map[string]json.RawMessage
	if err := FetchJSON(ctx, repository, descriptor, &document); err != nil {
		return ocispec.Descriptor{}, err
	}
	switch {
	case images.IsIndexType(descriptor.MediaType):
		if platform != nil {
			return ocispec.Descriptor{}, errors.New("nested image indexes are unsupported")
		}
		var children []ocispec.Descriptor
		if err := json.Unmarshal(document["manifests"], &children); err != nil {
			return ocispec.Descriptor{}, errors.New("image index has no manifests")
		}
		manifests, executable := make([]ocispec.Descriptor, 0, len(children)), false
		for _, child := range children {
			if child.ArtifactType == ContractMediaType {
				manifests = append(manifests, child)
				continue
			}
			if child.ArtifactType != "" || child.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
				continue
			}
			if child.Platform == nil || !SupportedPlatform(*child.Platform) {
				return ocispec.Descriptor{}, errors.New("prepared images must contain only Linux amd64 or arm64 executable manifests")
			}
			prepared, err := rewrite(ctx, repository, child, child.Platform, transform)
			if err != nil {
				return ocispec.Descriptor{}, err
			}
			child.Digest, child.Size, child.Data, child.URLs = prepared.Digest, prepared.Size, nil, nil
			manifests, executable = append(manifests, child), true
		}
		if !executable {
			return ocispec.Descriptor{}, errors.New("image index has no executable manifests")
		}
		document["manifests"], _ = json.Marshal(manifests)
		prepared, _ := json.Marshal(document)
		return oras.PushBytes(ctx, repository, descriptor.MediaType, prepared)
	case images.IsManifestType(descriptor.MediaType):
		return edit(ctx, repository, repository, descriptor.MediaType, document, platform, transform)
	default:
		return ocispec.Descriptor{}, fmt.Errorf("unsupported stdio image manifest %q", descriptor.MediaType)
	}
}

func Edit(ctx context.Context, source content.Fetcher, destination oras.Target, mediaType string, manifest []byte, transform func(*Image) error) (ocispec.Descriptor, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(manifest, &document); err != nil {
		return ocispec.Descriptor{}, err
	}
	return edit(ctx, source, destination, mediaType, document, nil, transform)
}

func edit(ctx context.Context, source content.Fetcher, destination oras.Target, mediaType string, document map[string]json.RawMessage, platform *ocispec.Platform, transform func(*Image) error) (ocispec.Descriptor, error) {
	var configDescriptor ocispec.Descriptor
	var layers []ocispec.Descriptor
	if err := cmp.Or(json.Unmarshal(document["config"], &configDescriptor), json.Unmarshal(document["layers"], &layers)); err != nil {
		return ocispec.Descriptor{}, err
	}
	var data json.RawMessage
	if err := FetchJSON(ctx, source, configDescriptor, &data); err != nil {
		return ocispec.Descriptor{}, err
	}
	var config map[string]json.RawMessage
	image := Image{Layers: layers, platform: platform, layerMediaType: ocispec.MediaTypeImageLayerGzip}
	if err := cmp.Or(json.Unmarshal(data, &config), json.Unmarshal(data, &image)); err != nil {
		return ocispec.Descriptor{}, err
	}
	_ = json.Unmarshal(config["config"], &image.Runtime)
	if mediaType == images.MediaTypeDockerSchema2Manifest {
		image.layerMediaType = images.MediaTypeDockerSchema2LayerGzip
	}
	if err := transform(&image); err != nil {
		return ocispec.Descriptor{}, err
	}
	config["config"], _ = json.Marshal(image.Runtime)
	config["rootfs"], _ = json.Marshal(image.RootFS)
	if len(image.History) != 0 {
		config["history"], _ = json.Marshal(image.History)
	}
	preparedConfig, _ := json.Marshal(config)
	newConfig, err := oras.PushBytes(ctx, destination, configDescriptor.MediaType, preparedConfig)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	configDescriptor.Digest, configDescriptor.Size, configDescriptor.Data, configDescriptor.URLs = newConfig.Digest, newConfig.Size, nil, nil
	document["config"], _ = json.Marshal(configDescriptor)
	document["layers"], _ = json.Marshal(append(image.Layers, image.appended...))
	prepared, _ := json.Marshal(document)
	return oras.PushBytes(ctx, destination, mediaType, prepared)
}

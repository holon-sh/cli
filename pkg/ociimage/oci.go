package ociimage

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

const (
	// BridgePath is where an adapted stdio image holds the mcp-bridge binary that serves it over HTTP.
	BridgePath         = "/mcp-bridge"
	DigestAnnotation   = "sh.holon.contract.digest"
	ContractMediaType  = "application/vnd.holon.mcp-contract.v1+json"
	dockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	dockerManifestV2   = "application/vnd.docker.distribution.manifest.v2+json"
	dockerLayerGzip    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

func IsIndexType(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageIndex || mediaType == dockerManifestList
}

func IsManifestType(mediaType string) bool {
	return mediaType == ocispec.MediaTypeImageManifest || mediaType == dockerManifestV2
}

type ImageConfig struct {
	ocispec.ImageConfig
	Extra jsontext.Value `json:",embed"`
}

type Image struct {
	ocispec.Image
	Config         *ImageConfig         `json:"config,omitempty"`
	Extra          jsontext.Value       `json:",embed"`
	Layers         []ocispec.Descriptor `json:"-"`
	platform       *ocispec.Platform
	layerMediaType string
}

func (image *Image) AppendLayer(layer ocispec.Descriptor, diffID digest.Digest, createdBy string) {
	image.Layers = append(image.Layers, layer)
	image.RootFS.DiffIDs = append(image.RootFS.DiffIDs, diffID)
	if len(image.History) != 0 {
		image.History = append(image.History, ocispec.History{CreatedBy: createdBy})
	}
}

type rawIndex struct {
	Manifests []ocispec.Descriptor `json:"manifests"`
	Extra     jsontext.Value       `json:",embed"`
}

type rawManifest struct {
	Config ocispec.Descriptor   `json:"config"`
	Layers []ocispec.Descriptor `json:"layers"`
	Extra  jsontext.Value       `json:",embed"`
}

func unmarshalOCI(data []byte, v any) error {
	return jsonv2.Unmarshal(data, v, json.DefaultOptionsV1())
}

func marshalOCI(v any) []byte {
	data, _ := jsonv2.Marshal(v, json.DefaultOptionsV1())
	return data
}

// FetchJSON decodes registry metadata, refusing documents larger than 4 MiB.
func FetchJSON(ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor, value any) error {
	if descriptor.Size <= 0 || descriptor.Size > 4<<20 {
		return errors.New("invalid image metadata size")
	}
	data, err := content.FetchAll(ctx, source, descriptor)
	if err != nil {
		return err
	}
	return unmarshalOCI(data, value)
}

func FetchReferenceJSON(ctx context.Context, target oras.ReadOnlyTarget, ref string, value any) error {
	_, data, err := oras.FetchBytes(ctx, target, ref, oras.FetchBytesOptions{MaxBytes: 4 << 20})
	if err != nil {
		return err
	}
	return unmarshalOCI(data, value)
}

func IndexBytes(artifactType string, manifests []ocispec.Descriptor, annotations map[string]string) []byte {
	data, _ := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		ArtifactType: artifactType, Manifests: manifests, Annotations: annotations,
	})
	return data
}

func Parse(image string) (reference.Named, error) {
	named, err := reference.ParseNamed(image)
	if err != nil {
		return nil, errors.New("package identifier must use an explicit OCI registry")
	}
	if digested, ok := named.(reference.Digested); ok {
		if digested.Digest().Algorithm() != digest.SHA256 {
			return nil, errors.New("package image requires a SHA-256 digest")
		}
		return named, nil
	}
	if _, ok := named.(reference.Tagged); !ok {
		return nil, errors.New("package image requires an explicit tag or digest")
	}
	return named, nil
}

func SupportedPlatform(platform ocispec.Platform) bool {
	return platform.OS == "linux" && slices.Contains([]string{"amd64", "arm64"}, platform.Architecture)
}

func fetchIndex(ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor) (rawIndex, error) {
	var index rawIndex
	if err := FetchJSON(ctx, source, descriptor, &index); err != nil {
		return rawIndex{}, err
	}
	if index.Manifests == nil {
		return rawIndex{}, errors.New("image index has no manifests")
	}
	return index, nil
}

func Copy(ctx context.Context, source oras.ReadOnlyTarget, destination oras.Target, image string, required ...string) (ocispec.Descriptor, error) {
	descriptor, err := source.Resolve(ctx, image)
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("resolve source image: %w", err)
	}
	if descriptor.Digest.Validate() != nil || descriptor.Digest.Algorithm() != digest.SHA256 {
		return ocispec.Descriptor{}, errors.New("source image did not resolve to SHA-256")
	}
	var index rawIndex
	var children, selected []ocispec.Descriptor
	switch {
	case IsIndexType(descriptor.MediaType):
		if index, err = fetchIndex(ctx, source, descriptor); err != nil {
			return ocispec.Descriptor{}, err
		}
		children = index.Manifests
	case IsManifestType(descriptor.MediaType):
		var manifest ocispec.Manifest
		var config ocispec.Image
		if err := FetchJSON(ctx, source, descriptor, &manifest); err != nil {
			return ocispec.Descriptor{}, err
		}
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
	for _, arch := range required {
		if !architectures[arch] {
			return ocispec.Descriptor{}, fmt.Errorf("image does not provide the installation's linux/%s architecture", arch)
		}
	}
	if len(selected) == len(children) {
		return descriptor, copyGraph(ctx, source, destination, descriptor)
	}
	for _, child := range selected {
		if err := copyGraph(ctx, source, destination, child); err != nil {
			return ocispec.Descriptor{}, err
		}
	}
	index.Manifests = selected
	return oras.PushBytes(ctx, destination, descriptor.MediaType, marshalOCI(index))
}

func copyGraph(ctx context.Context, source oras.ReadOnlyTarget, destination oras.Target, descriptor ocispec.Descriptor) error {
	if err := oras.CopyGraph(ctx, source, destination, descriptor, oras.DefaultCopyGraphOptions); err != nil {
		return fmt.Errorf("copy image into selected registry: %w", err)
	}
	return nil
}

func Rewrite(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, transform func(*Image) error) (ocispec.Descriptor, error) {
	return rewrite(ctx, repository, descriptor, nil, transform)
}

func rewrite(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, platform *ocispec.Platform, transform func(*Image) error) (ocispec.Descriptor, error) {
	switch {
	case IsIndexType(descriptor.MediaType):
		if platform != nil {
			return ocispec.Descriptor{}, errors.New("nested image indexes are unsupported")
		}
		index, err := fetchIndex(ctx, repository, descriptor)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		manifests, executable := make([]ocispec.Descriptor, 0, len(index.Manifests)), false
		for _, child := range index.Manifests {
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
		index.Manifests = manifests
		return oras.PushBytes(ctx, repository, descriptor.MediaType, marshalOCI(index))
	case IsManifestType(descriptor.MediaType):
		var doc rawManifest
		if err := FetchJSON(ctx, repository, descriptor, &doc); err != nil {
			return ocispec.Descriptor{}, err
		}
		return edit(ctx, repository, repository, descriptor.MediaType, doc, platform, transform)
	default:
		return ocispec.Descriptor{}, fmt.Errorf("unsupported stdio image manifest %q", descriptor.MediaType)
	}
}

func Edit(ctx context.Context, source content.Fetcher, destination oras.Target, mediaType string, manifest []byte, transform func(*Image) error) (ocispec.Descriptor, error) {
	var doc rawManifest
	if err := unmarshalOCI(manifest, &doc); err != nil {
		return ocispec.Descriptor{}, err
	}
	return edit(ctx, source, destination, mediaType, doc, nil, transform)
}

func edit(ctx context.Context, source content.Fetcher, destination oras.Target, mediaType string, doc rawManifest, platform *ocispec.Platform, transform func(*Image) error) (ocispec.Descriptor, error) {
	image := Image{Layers: doc.Layers, platform: platform, layerMediaType: ocispec.MediaTypeImageLayerGzip}
	if err := FetchJSON(ctx, source, doc.Config, &image); err != nil {
		return ocispec.Descriptor{}, err
	}
	if mediaType == dockerManifestV2 {
		image.layerMediaType = dockerLayerGzip
	}
	if err := transform(&image); err != nil {
		return ocispec.Descriptor{}, err
	}
	newConfig, err := oras.PushBytes(ctx, destination, doc.Config.MediaType, marshalOCI(image))
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	doc.Config.Digest, doc.Config.Size, doc.Config.Data, doc.Config.URLs = newConfig.Digest, newConfig.Size, nil, nil
	doc.Layers = image.Layers
	return oras.PushBytes(ctx, destination, mediaType, marshalOCI(doc))
}

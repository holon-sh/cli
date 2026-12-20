package ociimage

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"
)

const (
	// BridgePath is where an adapted stdio image holds the mcp-bridge binary that serves it over HTTP.
	BridgePath        = "/mcp-bridge"
	DigestAnnotation  = "sh.holon.contract.digest"
	ContractMediaType = "application/vnd.holon.mcp-contract.v1+json"
)

// FetchJSON decodes registry metadata, refusing documents larger than 4 MiB.
func FetchJSON(ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor, value any) error {
	if descriptor.Size <= 0 || descriptor.Size > 4<<20 {
		return errors.New("invalid image metadata size")
	}
	data, err := content.FetchAll(ctx, source, descriptor)
	if err != nil {
		return err
	}
	return jsonv2.Unmarshal(data, value, json.DefaultOptionsV1())
}

func FetchReferenceJSON(ctx context.Context, target oras.ReadOnlyTarget, ref string, value any) error {
	_, data, err := oras.FetchBytes(ctx, target, ref, oras.FetchBytesOptions{MaxBytes: 4 << 20})
	if err != nil {
		return err
	}
	return jsonv2.Unmarshal(data, value, json.DefaultOptionsV1())
}

func pushJSON(ctx context.Context, target oras.Target, mediaType string, value any) (ocispec.Descriptor, error) {
	data, _ := jsonv2.Marshal(value, json.DefaultOptionsV1())
	return oras.PushBytes(ctx, target, mediaType, data)
}

func IndexBytes(artifactType string, manifests []ocispec.Descriptor, annotations map[string]string) []byte {
	data, _ := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		ArtifactType: artifactType, Manifests: manifests, Annotations: annotations,
	})
	return data
}

func NewRepository(name string, credential auth.CredentialFunc, client *http.Client) (*remote.Repository, error) {
	repository, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	if credential == nil {
		store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
		if err != nil {
			return nil, fmt.Errorf("read source registry credentials: %w", err)
		}
		credential = credentials.Credential(store)
	}
	repository.Client = &auth.Client{Client: cmp.Or(client, retry.DefaultClient), Cache: auth.NewCache(), Credential: credential}
	return repository, nil
}

func SourceRepository(image string, client *http.Client) (*remote.Repository, error) {
	named, err := Parse(image)
	if err != nil {
		return nil, err
	}
	return NewRepository(named.Name(), nil, client)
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
	case images.IsIndexType(descriptor.MediaType):
		if err := FetchJSON(ctx, source, descriptor, &index); err != nil {
			return ocispec.Descriptor{}, err
		}
		children = index.Manifests
	case images.IsManifestType(descriptor.MediaType):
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
	for _, architecture := range required {
		if !architectures[architecture] {
			return ocispec.Descriptor{}, fmt.Errorf("image does not provide the installation's linux/%s architecture", architecture)
		}
	}
	copyOne := func(d ocispec.Descriptor) error {
		if err := oras.CopyGraph(ctx, source, destination, d, oras.DefaultCopyGraphOptions); err != nil {
			return fmt.Errorf("copy image into selected registry: %w", err)
		}
		return nil
	}
	if len(selected) == len(children) {
		return descriptor, copyOne(descriptor)
	}
	for _, child := range selected {
		if err := copyOne(child); err != nil {
			return ocispec.Descriptor{}, err
		}
	}
	index.Manifests = selected
	return pushJSON(ctx, destination, descriptor.MediaType, &index)
}

type (
	rawIndex struct {
		ocispec.Index
		Extra jsontext.Value `json:",embed"`
	}
	rawManifest struct {
		ocispec.Manifest
		Extra jsontext.Value `json:",embed"`
	}
	ImageConfig struct {
		ocispec.ImageConfig
		Extra jsontext.Value `json:",embed"`
	}
	Image struct {
		ocispec.Image
		Config         *ImageConfig         `json:"config,omitempty"`
		Extra          jsontext.Value       `json:",embed"`
		Layers         []ocispec.Descriptor `json:"-"`
		platform       *ocispec.Platform
		layerMediaType string
	}
)

func (image *Image) AppendLayer(layer ocispec.Descriptor, diffID digest.Digest, createdBy string) {
	image.Layers, image.RootFS.DiffIDs = append(image.Layers, layer), append(image.RootFS.DiffIDs, diffID)
	if len(image.History) != 0 {
		image.History = append(image.History, ocispec.History{CreatedBy: createdBy})
	}
}

func Rewrite(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, transform func(*Image) error) (ocispec.Descriptor, error) {
	return rewrite(ctx, repository, descriptor, nil, transform)
}

func rewrite(ctx context.Context, repository oras.Target, descriptor ocispec.Descriptor, platform *ocispec.Platform, transform func(*Image) error) (ocispec.Descriptor, error) {
	switch {
	case images.IsIndexType(descriptor.MediaType):
		if platform != nil {
			return ocispec.Descriptor{}, errors.New("nested image indexes are unsupported")
		}
		var index rawIndex
		if err := FetchJSON(ctx, repository, descriptor, &index); err != nil {
			return ocispec.Descriptor{}, err
		}
		if index.Manifests == nil {
			return ocispec.Descriptor{}, errors.New("image index has no manifests")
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
		return pushJSON(ctx, repository, descriptor.MediaType, &index)
	case images.IsManifestType(descriptor.MediaType):
		return edit(ctx, repository, repository, descriptor, platform, transform)
	default:
		return ocispec.Descriptor{}, fmt.Errorf("unsupported stdio image manifest %q", descriptor.MediaType)
	}
}

func Edit(ctx context.Context, source content.Fetcher, destination oras.Target, descriptor ocispec.Descriptor, transform func(*Image) error) (ocispec.Descriptor, error) {
	return edit(ctx, source, destination, descriptor, nil, transform)
}

func edit(ctx context.Context, source content.Fetcher, destination oras.Target, descriptor ocispec.Descriptor, platform *ocispec.Platform, transform func(*Image) error) (ocispec.Descriptor, error) {
	var manifest rawManifest
	if err := FetchJSON(ctx, source, descriptor, &manifest); err != nil {
		return ocispec.Descriptor{}, err
	}
	image := Image{Layers: manifest.Layers, platform: platform, layerMediaType: ocispec.MediaTypeImageLayerGzip}
	if descriptor.MediaType == images.MediaTypeDockerSchema2Manifest {
		image.layerMediaType = images.MediaTypeDockerSchema2LayerGzip
	}
	if err := FetchJSON(ctx, source, manifest.Config, &image); err != nil {
		return ocispec.Descriptor{}, err
	}
	if err := transform(&image); err != nil {
		return ocispec.Descriptor{}, err
	}
	newConfig, err := pushJSON(ctx, destination, manifest.Config.MediaType, &image)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	manifest.Config.Digest, manifest.Config.Size, manifest.Config.Data, manifest.Config.URLs = newConfig.Digest, newConfig.Size, nil, nil
	manifest.Layers = image.Layers
	return pushJSON(ctx, destination, descriptor.MediaType, &manifest)
}

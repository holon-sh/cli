package appartifact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/protocol"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

const (
	mediaType       = "application/vnd.holon.app-build.v1+json"
	indexType       = "application/vnd.holon.app-build.v1"
	DevelopmentTag  = "holon-dev"
	ReleasePrefix   = "holon-release-"
	MaxDocumentSize = 1 << 20
	FrozenBy        = "holon deploy"
)

var (
	ErrIncompatible = errors.New("unsupported app build")
	ErrNoSource     = errors.New("holon deploy did not freeze this image")
)

func ReleaseTag(buildDigest digest.Digest) string { return ReleasePrefix + buildDigest.Encoded() }

func validate(r protocol.BuildRecord) error {
	remote := r.Runtime.Remote
	if r.SchemaVersion != 1 || !protocol.ValidAppName(r.AppName) || len(r.Runtime.Env) > 64 || remote == nil && !protocol.ValidPort(int(r.Runtime.Port)) {
		return errors.New("unsupported or invalid app build metadata")
	}
	if len(r.Runtime.Bindings) > 64 || !protocol.ValidAppNames(r.Runtime.Bindings) || slices.Contains(r.Runtime.Bindings, r.AppName) {
		return errors.New("app build bindings must contain at most 64 unique, valid app names without self-reference")
	}
	if !protocol.ValidBindingSettings(r.Runtime.Bindings, r.Runtime.BindingSettings) {
		return errors.New("app build binding settings must name declared bindings and valid parameters")
	}
	for name, input := range r.Runtime.Env {
		if !protocol.ValidEnvName(name) {
			return fmt.Errorf("invalid input %q", name)
		}
		if err := input.Validate(); err != nil {
			return err
		}
	}
	if !protocol.ValidArgs(r.Runtime.Env, r.Runtime.Args) || !protocol.ValidEnvTemplates(r.Runtime.Env, r.Runtime.EnvTemplates) {
		return errors.New("app build args and environment templates must name declared inputs")
	}
	if remote == nil {
		return nil
	}
	if r.Runtime.Binding || r.Runtime.Port != 0 || r.Runtime.Args != nil || r.Runtime.EnvTemplates != nil {
		return errors.New("a remote app build cannot be a binding or declare port, args or environment templates")
	}
	return remote.Validate(r.Runtime.Env)
}

func Publish(ctx context.Context, repository oras.Target, image ocispec.Descriptor, record protocol.BuildRecord, host protocol.Host) (ocispec.Descriptor, error) {
	if err := validate(record); err != nil {
		return ocispec.Descriptor{}, err
	}
	data, _ := json.Marshal(record)
	if len(data) > MaxDocumentSize {
		return ocispec.Descriptor{}, errors.New("app build metadata exceeds limit")
	}
	layer, err := oras.PushBytes(ctx, repository, mediaType, data)
	var metadata ocispec.Descriptor
	if err == nil {
		metadata, err = oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, indexType, oras.PackManifestOptions{
			Layers: []ocispec.Descriptor{layer}, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
		})
	}
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	index := ociimage.IndexBytes(indexType, []ocispec.Descriptor{image, metadata}, nil)
	descriptor, tag := content.NewDescriptorFromBytes(ocispec.MediaTypeImageIndex, index), DevelopmentTag
	if host == protocol.AdminHost {
		tag = ReleaseTag(descriptor.Digest)
	}
	if _, err := oras.TagBytes(ctx, repository, ocispec.MediaTypeImageIndex, index, tag); err == nil {
		return descriptor, nil
	}
	if observed, err := repository.Resolve(ctx, tag); err == nil && observed.Digest == descriptor.Digest {
		return descriptor, nil
	}
	return ocispec.Descriptor{}, errors.New("app build publication was not confirmed; the image is uploaded, but deployment was not submitted")
}

func PushIndex(ctx context.Context, target oras.Target, artifactType string, manifests []ocispec.Descriptor, tags ...string) (ocispec.Descriptor, error) {
	return oras.TagBytesN(ctx, target, ocispec.MediaTypeImageIndex, ociimage.IndexBytes(artifactType, manifests, nil), tags, oras.DefaultTagBytesNOptions)
}

func ReadIndex(ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor) (ocispec.Descriptor, ocispec.Descriptor, error) {
	index, err := fetchJSON[ocispec.Index](ctx, source, descriptor)
	if err != nil {
		return ocispec.Descriptor{}, ocispec.Descriptor{}, err
	}
	if index.ArtifactType != indexType || len(index.Manifests) != 2 {
		return ocispec.Descriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: missing metadata; rebuild with a current Holon CLI", ErrIncompatible)
	}
	image, metadata := index.Manifests[0], index.Manifests[1]
	if !protocol.ValidDigest(image.Digest.String()) {
		return ocispec.Descriptor{}, ocispec.Descriptor{}, fmt.Errorf("%w: invalid descriptors", ErrIncompatible)
	}
	return image, metadata, nil
}

func Read(ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor) (protocol.BuildRecord, ocispec.Descriptor, error) {
	image, metadata, err := ReadIndex(ctx, source, descriptor)
	if err != nil {
		return protocol.BuildRecord{}, ocispec.Descriptor{}, err
	}
	manifest, err := fetchJSON[ocispec.Manifest](ctx, source, metadata)
	if err != nil {
		return protocol.BuildRecord{}, ocispec.Descriptor{}, err
	}
	if manifest.ArtifactType != indexType || len(manifest.Layers) != 1 || manifest.Layers[0].MediaType != mediaType {
		return protocol.BuildRecord{}, ocispec.Descriptor{}, fmt.Errorf("%w: metadata format", ErrIncompatible)
	}
	record, err := fetchJSON[protocol.BuildRecord](ctx, source, manifest.Layers[0])
	if err != nil {
		return protocol.BuildRecord{}, ocispec.Descriptor{}, err
	}
	if err := validate(record); err != nil {
		return protocol.BuildRecord{}, ocispec.Descriptor{}, fmt.Errorf("%w: %w", ErrIncompatible, err)
	}
	return record, image, nil
}

func SourceLayer(ctx context.Context, source content.Fetcher, image ocispec.Descriptor) (ocispec.Descriptor, error) {
	index, err := fetchJSON[ocispec.Index](ctx, source, image)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	i := slices.IndexFunc(index.Manifests, func(c ocispec.Descriptor) bool { return c.Platform != nil && ociimage.SupportedPlatform(*c.Platform) })
	if i < 0 {
		return ocispec.Descriptor{}, ErrNoSource
	}
	manifest, err := fetchJSON[ocispec.Manifest](ctx, source, index.Manifests[i])
	var config ocispec.Image
	if err == nil {
		config, err = fetchJSON[ocispec.Image](ctx, source, manifest.Config)
	}
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	if made := slices.DeleteFunc(config.History, func(step ocispec.History) bool { return step.EmptyLayer }); len(made) == len(manifest.Layers) {
		for i, step := range slices.Backward(made) {
			if step.CreatedBy == FrozenBy {
				return manifest.Layers[i], nil
			}
		}
	}
	return ocispec.Descriptor{}, ErrNoSource
}

func fetchJSON[T any](ctx context.Context, source content.Fetcher, descriptor ocispec.Descriptor) (T, error) {
	var target T
	if descriptor.Size < 0 || descriptor.Size > MaxDocumentSize || !protocol.ValidDigest(descriptor.Digest.String()) {
		return target, fmt.Errorf("%w: invalid or oversized metadata descriptor", ErrIncompatible)
	}
	data, err := content.FetchAll(ctx, source, descriptor)
	if err != nil {
		return target, err
	}
	if err := json.Unmarshal(data, &target); err != nil {
		return target, fmt.Errorf("%w: invalid metadata JSON", ErrIncompatible)
	}
	return target, nil
}

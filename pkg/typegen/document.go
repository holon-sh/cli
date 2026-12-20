package typegen

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/protocol"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
)

// MaxContractBytes is the largest contract document Holon reads.
const MaxContractBytes = 16 << 20

type Metadata struct {
	Identity Identity          `json:"identity"`
	Schema   *Contract         `json:"schema,omitempty"`
	Requires map[string]string `json:"requires,omitempty"`
}

func (m *Metadata) check() error {
	if m.Identity.Name == "" || m.Identity.Version == "" {
		return errors.New("identity name and version must be nonempty")
	}
	for alias, reference := range m.Requires {
		if alias == "" {
			return errors.New("dependency aliases must be nonempty")
		}
		if !protocol.ValidDigest(reference) {
			return fmt.Errorf("dependency %s requires a SHA-256 digest", alias)
		}
	}
	if m.Schema == nil {
		return nil
	}
	return m.Schema.check()
}

// Document retains the bytes a registry digest names. Copy Data when publishing;
// marshaling Metadata again would give a different digest for some valid documents.
type Document struct {
	*Metadata
	Data   []byte
	Digest string
}

// ParseDocument validates a document and retains its exact bytes.
func ParseDocument(data []byte) (*Document, error) {
	if len(data) > MaxContractBytes {
		return nil, fmt.Errorf("contract document exceeds %d bytes", MaxContractBytes)
	}
	metadata := &Metadata{}
	if err := jsonv2.Unmarshal(data, metadata, jsonv2.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, err
	}
	if err := metadata.check(); err != nil {
		return nil, err
	}
	return &Document{Metadata: metadata, Data: bytes.Clone(data), Digest: digest.FromBytes(data).String()}, nil
}

// NewDocument serializes a newly observed contract. Schema numbers retain their precision.
func NewDocument(metadata *Metadata) (*Document, error) {
	data, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	return ParseDocument(data)
}

// FetchDocument reads a blob by digest, bounds its size and verifies its bytes.
// The same reader serves an image's own document and its pinned dependencies.
func FetchDocument(ctx context.Context, blobs registry.BlobStore, reference string) (*Document, error) {
	if !protocol.ValidDigest(reference) {
		return nil, fmt.Errorf("contract requires a SHA-256 digest: %q", reference)
	}
	descriptor, reader, err := blobs.FetchReference(ctx, reference)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	if descriptor.Size <= 0 || descriptor.Size > MaxContractBytes {
		return nil, fmt.Errorf("invalid contract document size %d", descriptor.Size)
	}
	// Verify the requested digest even for a caller-supplied BlobStore.
	descriptor.Digest = digest.Digest(reference)
	data, err := content.ReadAll(reader, descriptor)
	if err != nil {
		return nil, fmt.Errorf("contract blob %s failed verification: %w", reference, err)
	}
	return ParseDocument(data)
}

// ReadDocument reads an image index's contract annotation, then the named blob.
// The contract manifest remains in the index for copying and garbage collection;
// it is not part of the read path.
func ReadDocument(ctx context.Context, repository *remote.Repository, descriptor ocispec.Descriptor) (*Document, error) {
	if !images.IsIndexType(descriptor.MediaType) {
		return nil, nil
	}
	var index ocispec.Index
	if err := ociimage.FetchJSON(ctx, repository, descriptor, &index); err != nil {
		return nil, err
	}
	if reference := index.Annotations[ociimage.DigestAnnotation]; reference != "" {
		return FetchDocument(ctx, repository.Blobs(), reference)
	}
	return nil, nil
}

func resolveTypeMetadata(ctx context.Context, image string, o Options) (*Document, error) {
	repository, err := ociimage.SourceRepository(image, o.HTTPClient)
	if err != nil {
		return nil, err
	}
	descriptor, err := repository.Resolve(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("resolve dependency contract for %s: %w", image, err)
	}
	return ReadDocument(ctx, repository, descriptor)
}

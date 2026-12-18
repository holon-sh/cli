package installation

import (
	"context"
	"embed"
	"io/fs"
	"sync"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/pkg/ociimage"
)

//go:embed bridge-payloads/*
var bridgePayloads embed.FS

var bridges, _ = fs.Sub(bridgePayloads, "bridge-payloads")

var checkedLayers sync.Map

func adaptStdio(ctx context.Context, repository *remote.Repository, image ocispec.Descriptor, origin string) (ocispec.Descriptor, error) {
	options := ociimage.AdaptOptions{
		Origin: origin, Source: repository.Reference.String() + "@" + image.Digest.String(), CheckedLayers: &checkedLayers, Bridges: bridges,
	}
	return ociimage.Rewrite(ctx, repository, image, func(config *ociimage.Image) error {
		return ociimage.AdaptRuntime(ctx, repository, config, options)
	})
}

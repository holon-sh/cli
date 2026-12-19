package installation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"

	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

type buildOptions struct {
	manager    *Client
	host       protocol.Host
	session    string
	build      *buildSession
	Env        []string
	HTTPClient *http.Client
	output     *progressOutput
}

func shipApps(ctx context.Context, manifest manifestSpec, upload *imageUpload, options buildOptions) (manifestSpec, error) {
	manifest.Apps = slices.Clone(manifest.Apps)
	group, ctx := errgroup.WithContext(ctx)
	for i := range manifest.Apps {
		app := &manifest.Apps[i]
		if app.Path != "" || app.resolved.Remote != nil {
			continue
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			if app.resolved.pkg != nil {
				build, err := importRegistryBuild(ctx, options.manager, options.host, *app)
				app.resolved.Image, app.resolved.Port = build.Image, build.Runtime.Port
				return err
			}
			var err error
			app.resolved.Image, err = upload.push(ctx, *app, func(repository *remote.Repository, _ protocol.UploadGrant) (ocispec.Descriptor, error) {
				image, err := importImage(ctx, app.resolved.Image, repository, options.HTTPClient)
				if err != nil {
					return image, fmt.Errorf("import %s: %w", app.Name, err)
				}
				if app.resolved.stdio {
					if image, err = adaptStdio(ctx, repository, image, options.manager.client.baseURL); err != nil {
						return image, fmt.Errorf("adapt stdio app %s: %w", app.Name, err)
					}
				}
				return image, nil
			})
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return manifestSpec{}, err
	}
	return manifest, nil
}

func buildSources(ctx context.Context, manifest manifestSpec, upload *imageUpload, options buildOptions) (manifestSpec, error) {
	manifest.Apps = slices.Clone(manifest.Apps)
	group, ctx := errgroup.WithContext(ctx)
	for i := range manifest.Apps {
		app := &manifest.Apps[i]
		if app.Path == "" {
			continue
		}
		if options.host == protocol.DevHost {
			if _, err := sourceAppEntry(*app, app.resolved.types.root); err != nil {
				return manifestSpec{}, err
			}
			app.resolved.Port, app.resolved.Source = 0, true
			continue
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			var err error
			app.resolved.Image, err = buildSource(ctx, *app, upload, options)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return manifestSpec{}, err
	}
	return manifest, nil
}

func (u *imageUpload) push(
	ctx context.Context, app manifestApp, image func(*remote.Repository, protocol.UploadGrant) (ocispec.Descriptor, error),
) (string, error) {
	var reference string
	err := u.repository(ctx, app.Name, func(repository *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repository, grant)
		if err != nil {
			return err
		}
		if u.host == protocol.AdminHost && grant.Grant != "" {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			record := mcpregistry.BuildRecord(app.resolved.App, app.resolved.descriptor)
			if _, err = appartifact.Publish(ctx, repository, pushed, record, u.host); err != nil {
				return err
			}
		}
		reference = repository.Reference.String() + "@" + pushed.Digest.String()
		return nil
	})
	return reference, err
}

func validateUploadGrant(grant protocol.UploadGrant, manifest manifestSpec) error {
	if !protocol.ValidRegistryHost(grant.Registry) {
		return errors.New("upload grant has an invalid registry")
	}
	if grant.Grant != "" && !validToken(grant.Grant) {
		return errors.New("upload grant is invalid")
	}
	if i := slices.IndexFunc(manifest.Apps, func(app manifestApp) bool { return !protocol.ValidRepository(grant.Repositories[app.Name]) }); i >= 0 {
		return fmt.Errorf("upload grant has an invalid repository for %s", manifest.Apps[i].Name)
	}
	return nil
}

func regularNoSymlink(path, label string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file, not a symlink or directory: %s", label, path)
	}
	return nil
}

type imageUpload struct {
	buildOptions
	manifest manifestSpec

	mu           sync.Mutex
	grant        protocol.UploadGrant
	renewed      bool
	repositories map[string]*remote.Repository
}

func (u *imageUpload) destination(ctx context.Context, app, rejected string) (*remote.Repository, protocol.UploadGrant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.grant.Registry == "" || rejected != "" && rejected == u.grant.Grant && !u.renewed {
		grant, err := imageDestination(ctx, u.manager, u.host, u.manifest)
		if err == nil {
			err = validateUploadGrant(grant, u.manifest)
		}
		if err != nil {
			return nil, grant, err
		}
		if u.grant.Registry != "" {
			if grant.Registry != u.grant.Registry || !maps.Equal(grant.Repositories, u.grant.Repositories) {
				return nil, grant, errors.New("upload destination changed during renewal")
			}
			u.renewed = true
		}
		u.grant, u.repositories = grant, map[string]*remote.Repository{}
	}
	if u.repositories[app] == nil {
		repository, err := imageRepository(u.grant.Registry+"/"+u.grant.Repositories[app], u.grant.Grant, u.HTTPClient)
		if err != nil {
			return nil, u.grant, err
		}
		u.repositories[app] = repository
	}
	return u.repositories[app], u.grant, nil
}

func (u *imageUpload) repository(ctx context.Context, app string, operation func(*remote.Repository, protocol.UploadGrant) error) error {
	repository, grant, err := u.destination(ctx, app, "")
	if err != nil {
		return err
	}
	err = operation(repository, grant)
	var response *errcode.ErrorResponse
	if grant.Grant != "" && errors.As(err, &response) &&
		slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden}, response.StatusCode) {
		if repository, grant, err = u.destination(ctx, app, grant.Grant); err == nil {
			err = operation(repository, grant)
		}
	}
	return err
}

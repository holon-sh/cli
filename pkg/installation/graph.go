package installation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

func resolveManifestGraph(ctx context.Context, manifest manifestSpec, apps ...string) (manifestSpec, error) {
	lookup := manifest.appLookup()
	if len(apps) == 0 {
		apps = make([]string, 0, len(manifest.Apps)+len(manifest.sources))
		for _, declared := range [][]manifestApp{manifest.Apps, manifest.sources} {
			for _, app := range declared {
				apps = append(apps, app.Name)
			}
		}
	}
	resolved := manifest
	resolved.Apps = nil
	done, roots := make(map[string]bool, len(apps)), len(apps)
	for i := 0; i < len(apps); i++ {
		name := apps[i]
		if done[name] {
			continue
		}
		app, err := lookup.app(name)
		if err != nil {
			if i >= roots || slices.Contains(apps[roots:], name) {
				done[name] = true
				continue
			}
			return manifestSpec{}, err
		}
		access := cmp.Or(app.Access, manifest.access, manifest.deployed[name].Access)
		if access == nil {
			return manifestSpec{}, fmt.Errorf("app %s needs an access rule: pass --public or --oauth", name)
		}
		registries := app.Registries
		if !slices.ContainsFunc(manifest.Apps, func(declared manifestApp) bool { return declared.Name == name }) {
			registries = manifest.deployed[name].Registries
		}
		app.resolved = resolvedApp{App: protocol.App{
			Name: app.Name, Mount: app.Mount, Image: app.Image, Access: access, Registries: registries,
		}}
		if app.Path != "" {
			info, statErr := os.Stat(app.Path)
			if statErr != nil {
				return manifestSpec{}, fmt.Errorf("%s path: %w", app.Name, statErr)
			}
			if !info.IsDir() {
				return manifestSpec{}, fmt.Errorf("%s path must be a directory", app.Name)
			}
			app.resolved.descriptor, err = readServerDescriptor(filepath.Join(app.Path, "server.json"))
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		} else if app.registry != nil {
			app.resolved.descriptor, err = mcpregistry.Fetch(ctx, nil, *app.registry)
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s descriptor: %w", app.Name, err)
		}
		if descriptor := app.resolved.descriptor; descriptor != nil {
			descriptor.Declare(&app.resolved.BuildRuntime)
		}
		if err := cmp.Or(resolveApp(&app), app.resolved.Egress.Validate(app.resolved.Env)); err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		resolved.Apps = append(resolved.Apps, app)
		done[name] = true
		apps = append(apps, app.resolved.Requires...)
	}
	slices.SortFunc(resolved.Apps, func(a, b manifestApp) int { return strings.Compare(a.Name, b.Name) })
	declared := resolved.declarations()
	if err := protocol.ValidateAppMounts(declared); err != nil {
		return manifestSpec{}, err
	}
	for _, name := range resolved.installed() {
		declared = append(declared, protocol.App{Name: name})
	}
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return manifestSpec{}, errors.New(strings.Join(problems, "; "))
	}
	return resolved, nil
}

func (p manifestSpec) installed() []string {
	seen := make(map[string]bool, len(p.Apps))
	for _, app := range p.Apps {
		seen[app.Name] = true
	}
	var names []string
	for _, app := range p.Apps {
		for _, name := range app.resolved.Requires {
			if !seen[name] {
				names = append(names, name)
				seen[name] = true
			}
		}
	}
	return names
}

func resolveApp(app *manifestApp) error {
	if app.remote != "" {
		app.resolved.Remote = &protocol.Remote{URL: app.remote}
		return app.resolved.Remote.Validate(nil)
	}
	d := app.resolved.descriptor
	pkg, port := mcpregistry.Package{Environment: app.environment()}, 0
	if d != nil && (len(d.Packages) != 0 || app.registry != nil) {
		registryType := "oci"
		if app.registry != nil {
			registryType = ""
		}
		var err error
		if pkg, err = mcpregistry.SelectPackage(d, protocol.PackageSelection{RegistryType: registryType}); err != nil {
			return err
		}
		if port, err = pkg.Port(); err != nil {
			return err
		}
	}
	if app.registry != nil {
		if pkg.RegistryType == "oci" {
			app.resolved.Image = pkg.Identifier
		} else {
			app.resolved.pkg = &protocol.RegistrySource{RegistryRef: *app.registry, Package: &protocol.PackageSelection{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier}}
		}
	}
	app.resolved.stdio = pkg.Transport.Type == "stdio"
	catalog, err := pkg.App(nil)
	if err != nil {
		return err
	}
	app.resolved.catalogEnv = catalog.Env
	declared := catalog
	if len(app.Arguments) != 0 {
		if declared, err = pkg.App(app.Arguments); err != nil {
			return err
		}
	}
	app.resolved.Env, app.resolved.EnvTemplates, app.resolved.Args = declared.Env, declared.EnvTemplates, declared.Args
	app.resolved.Port = int32(cmp.Or(port, ptr.Deref(app.Port, 0), 3000))
	return nil
}

// environment declares an image app's env as package environment variables: a
// literal sets the variable, and a secret is a required input of the same name.
func (a manifestApp) environment() []mcpregistry.DescriptorInput {
	inputs := make([]mcpregistry.DescriptorInput, 0, len(a.Env))
	for name, value := range a.Env {
		secret := value.Secret != ""
		inputs = append(inputs, mcpregistry.DescriptorInput{
			Name: name, InputFields: mcpregistry.InputFields{Value: value.Value, IsSecret: secret, IsRequired: secret},
		})
	}
	return inputs
}

func (p manifestSpec) declarations() []protocol.App {
	apps := make([]protocol.App, 0, len(p.Apps))
	for _, app := range p.Apps {
		apps = append(apps, app.resolved.App)
	}
	return apps
}

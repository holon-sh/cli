package installation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

func TestRegistryPackagesImportOnTheServerAndBindArguments(t *testing.T) {
	manifest, err := parseManifest([]byte(`apps:
- name: echo
  registry:
    name: com.example/echo
    version: "1.0.0"
    package: {registryType: npm}
  arguments:
    --workspace: legal
    --api-key: {secret: API_KEY}
  access: {server: {}}
`), "holon.yaml")
	if err != nil {
		t.Fatal(err)
	}
	app := &manifest.Apps[0]
	app.resolved.App = protocol.App{Name: app.Name, Access: app.Access}
	app.resolved.descriptor = &mcpregistry.Descriptor{
		Name: app.Registry.Name, Version: app.Registry.Version, Description: "Echo tools", Packages: []mcpregistry.Package{{
			RegistryType: "npm", Identifier: "echo", Version: "1.2.3", Transport: mcpregistry.Transport{Type: "stdio"},
			Environment: []mcpregistry.DescriptorInput{{Name: "API_TOKEN", InputFields: mcpregistry.InputFields{IsSecret: true, IsRequired: true}}},
			PackageArguments: []mcpregistry.DescriptorInput{
				{Type: "named", Name: "--workspace", InputFields: mcpregistry.InputFields{IsRequired: true}},
				{Type: "named", Name: "--api-key", InputFields: mcpregistry.InputFields{IsRequired: true, IsSecret: true}},
			},
		}},
	}
	if err := resolveApp(app); err != nil {
		t.Fatal(err)
	}
	ref := protocol.AppBuildRef{Repository: "holon/importer/echo", ArtifactDigest: "sha256:" + strings.Repeat("a", 64)}
	image := "registry.example/holon/importer/echo@sha256:" + strings.Repeat("b", 64)
	for _, phase := range []string{"Succeeded", "Failed", "Running"} {
		t.Run(phase, func(t *testing.T) {
			h := newRunHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h.control.Handle([]string{protocol.ToolImportRegistryPackage}, nil, func(w http.ResponseWriter, r *http.Request) {
				installationtest.AssertOrigin(t, r, "dev."+h.baseHost)
				var input protocol.ImportRegistryPackageRequest
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				selection := &protocol.PackageSelection{RegistryType: "npm", Identifier: "echo"}
				if input.App != "echo" || input.Registry.Name != "com.example/echo" || input.Registry.Version != "1.0.0" ||
					!reflect.DeepEqual(input.Registry.Package, selection) {
					t.Errorf("import request = %+v", input)
				}
				installationtest.WriteJSON(w, protocol.Import{ID: "12ab34cd", Phase: "Pending"})
			})
			h.control.Handle([]string{protocol.ToolGetImport}, map[string]string{"id": "12ab34cd"}, func(w http.ResponseWriter, r *http.Request) {
				installationtest.AssertOrigin(t, r, "dev."+h.baseHost)
				status := protocol.Import{ID: "12ab34cd", Phase: phase, Message: "native-package runs an install script"}
				if phase == "Succeeded" {
					status.Build = &ref
				}
				installationtest.WriteJSON(w, status)
				if phase == "Running" {
					cancel()
				}
			})
			h.control.Handle([]string{protocol.ToolResolveAppBuild}, nil, func(w http.ResponseWriter, r *http.Request) {
				var input protocol.AppBuildRef
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
				}
				if input != ref {
					t.Errorf("resolve build = %+v", input)
				}
				installationtest.WriteJSON(w, protocol.ResolvedAppBuild{AppBuildRef: ref, Image: image, BuildRecord: protocol.BuildRecord{
					Runtime: protocol.BuildRuntime{Port: 8080},
				}})
			})
			h.start(t)
			manager, err := NewClient(t.Context(), h.run.Auth)
			if err != nil {
				t.Fatal(err)
			}
			shipped, err := shipApps(ctx, manifest, nil, buildOptions{manager: manager, host: protocol.DevHost})
			switch phase {
			case "Failed":
				if err == nil || !strings.Contains(err.Error(), "native-package runs an install script") {
					t.Fatalf("failure = %v", err)
				}
			case "Running":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation = %v", err)
				}
			default:
				want := []protocol.App{{
					Name: "echo", Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}, Image: image, Port: 8080,
					Args: []protocol.Template{"--workspace={WORKSPACE}", "--api-key={API_KEY}"},
					Env: map[string]protocol.Input{
						"API_TOKEN": {IsSecret: true, IsRequired: true}, "WORKSPACE": {Value: new("legal")}, "API_KEY": {IsRequired: true, IsSecret: true},
					},
				}}
				if diff := cmp.Diff(want, shipped.declarations(), cmpopts.EquateEmpty()); err != nil || diff != "" {
					t.Fatalf("deployed apps: %v (-want +got):\n%s", err, diff)
				}
			}
		})
	}
}

package installation

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/protocol"
)

func TestDeployTypesCallsToAppsOnTheInstallation(t *testing.T) {
	t.Parallel()
	var built typegen.Served
	if err := json.Unmarshal([]byte(servedContract), &built); err != nil {
		t.Fatal(err)
	}
	pinned, err := built.Document("pokeapi")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, contract                       string
		status                               int
		untyped, deployed, declared, wantErr bool
	}{
		{
			name:     "an app the deployment runs is read however long its catalog",
			contract: strings.Replace(servedContract, `"name":"lookup"`, `"name":"lookup","description":"`+strings.Repeat("a", 1<<20)+`"`, 1),
			deployed: true,
		},
		{name: "a contract that changed on the installation stops the deployment", contract: strings.Replace(servedContract, `"lookup"`, `"search"`, 1), deployed: true, wantErr: true},
		{name: "an app in neither place stops the deployment of a caller that types no calls to it", status: http.StatusNotFound, untyped: true, wantErr: true},
		{name: "an app the deployment runs is not read when the caller types no calls to it", status: http.StatusNotFound, untyped: true, deployed: true},
		{name: "a contract the deployer cannot read does not stop the deployment", status: http.StatusForbidden, deployed: true},
		{name: "a remote the deployment names never stops the deployment of a caller built against it", declared: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t)
			document := descriptorDocument("checkout")
			identity := typegen.Identity{Name: document["name"].(string), Version: document["version"].(string)}
			metadata := &typegen.Metadata{Identity: identity, Requires: map[string]string{"pokeapi": pinned.Digest}}
			docs := []*typegen.Document{pinned}
			if test.untyped {
				metadata.Requires, docs = nil, nil
			}
			production := protocol.SessionResponse{
				Name: protocol.ProductionName, UID: "production-uid", Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			}
			if test.deployed {
				production.Apps = []protocol.App{{Name: "pokeapi", Remote: &protocol.Remote{URL: "https://pokeapi.example/mcp"}}}
			}
			document["packages"].([]any)[0].(map[string]any)["identifier"] = publishTypeMetadata(t, h.registry,
				strings.TrimPrefix(h.registryServer.URL, "https://"), "checkout", metadata, docs...)
			document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"pokeapi": map[string]any{"url": "https://pokeapi.example/mcp"}}}}}
			catalog := descriptorRegistry(t, document)
			args := []string{"deploy", "checkout=" + catalog.Registry + "/v0.1/servers/" + url.PathEscape(catalog.Name) + "/versions/" + catalog.Version}
			if test.declared {
				args = append(args, "pokeapi=https://pokeapi.example/mcp")
			}
			h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: h.server.URL, UID: "test-installation"}})
			})
			h.control.Handle([]string{protocol.ToolGetAppContract}, map[string]string{"session": protocol.ProductionName, "app": "pokeapi"},
				func(w http.ResponseWriter, _ *http.Request) {
					if test.status != 0 {
						w.WriteHeader(test.status)
						return
					}
					installationtest.WriteJSON(w, json.RawMessage(test.contract))
				})
			h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, _ *http.Request) {
				grant := buildGrant(h.registryServer)
				grant.Repositories = map[string]string{"checkout": "holon/upload/checkout", "pokeapi": "holon/upload/pokeapi"}
				installationtest.WriteJSON(w, grant)
			})
			var updated bool
			h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": protocol.ProductionName},
				func(w http.ResponseWriter, r *http.Request) {
					if installationtest.ToolName(r) == protocol.ToolUpdateSession {
						updated = true
						if !test.declared {
							var input protocol.UpdateSessionRequest
							if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
								t.Error(err)
							} else if len(input.Desired.Apps) != 1 || input.Desired.Apps[0].Name != "checkout" || input.Desired.Apps[0].Access.Server.OAuth != nil {
								t.Errorf("updated apps = %+v, want only checkout, public without an identity provider", input.Desired.Apps)
							}
						}
					}
					installationtest.WriteJSON(w, production)
				})
			h.start(t)
			if err := executeCommand(t.Context(), args, nil, nil, h.run); (err != nil) != test.wantErr || updated == test.wantErr {
				t.Fatalf("deploy = %v, updated = %t; want err=%t", err, updated, test.wantErr)
			}
		})
	}
}

func publishTypeMetadata(t *testing.T, fixture *imageRegistry, registry, repository string, metadata *typegen.Metadata, documents ...*typegen.Document) string {
	t.Helper()
	own, err := typegen.NewDocument(metadata)
	if err != nil {
		t.Fatal(err)
	}
	layers := []ocispec.Descriptor{fixture.add(repository, "blobs", ociimage.ContractMediaType, own.Data)}
	for _, doc := range documents {
		layers = append(layers, fixture.add(repository, "blobs", ociimage.ContractMediaType, doc.Data))
	}
	artifact := fixture.add(repository, "manifests", ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, ArtifactType: ociimage.ContractMediaType,
		Config: fixture.add(repository, "blobs", ocispec.MediaTypeEmptyJSON, []byte("{}")), Layers: layers,
	})
	artifact.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	index := fixture.add(repository, "manifests", ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests:   []ocispec.Descriptor{fixture.addImage(repository, ocispec.ImageConfig{}), artifact},
		Annotations: map[string]string{ociimage.DigestAnnotation: own.Digest},
	})
	return registry + "/" + repository + "@" + index.Digest.String()
}

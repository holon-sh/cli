package installation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	gocmp "github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

func buildRegistry(t *testing.T) (*imageRegistry, *httptest.Server) {
	t.Helper()
	fixture := newImageRegistry()
	server := httptest.NewTLSServer(fixture)
	t.Cleanup(server.Close)
	return fixture, server
}

func buildGrant(server *httptest.Server) protocol.UploadGrant {
	return protocol.UploadGrant{Grant: "grant-secret", Registry: strings.TrimPrefix(server.URL, "https://"), Repositories: map[string]string{"alpha": "holon/upload/alpha"}}
}

const sourcePackage = `{"private":true,"engines":{"node":">=22.20.0 <23"}}`

const buildSessionName = "build-session"

type buildCall struct {
	app   string
	plan  runtimecontract.Plan
	build runtimecontract.Build
	files map[string][]byte
}

type buildFixture struct {
	base                  digest.Digest
	failure               string
	contractRan, checkRan *runtimecontract.Ran
	duringFreeze          func()

	mu       sync.Mutex
	sessions int
	deleted  int
	running  []protocol.App
	calls    []buildCall
}

func serveBuilds(t *testing.T, h *runHarness) *buildFixture {
	t.Helper()
	f := &buildFixture{base: addTestBase(t, h.registry)}
	session := protocol.SessionResponse{
		Name: buildSessionName, UID: "build-uid", Revision: "1", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}},
	}
	h.control.Handle([]string{protocol.ToolCreateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		installationtest.AssertOrigin(t, r, "dev."+h.baseHost)
		request := decodeJSON[protocol.AppsRequest](t, r)
		for _, app := range request.Apps {
			if app.Source && (app.Access == nil || app.Access.Server == nil || app.Access.Server.Callers == nil || len(app.Access.Server.Callers) != 0) {
				t.Errorf("build session lets callers reach %+v", app)
			}
		}
		f.mu.Lock()
		f.sessions++
		f.running = request.Apps
		f.mu.Unlock()
		installationtest.WriteJSON(w, session)
	})
	h.control.Handle([]string{protocol.ToolGetAppContract}, map[string]string{"session": buildSessionName}, func(w http.ResponseWriter, r *http.Request) {
		name := installationtest.ToolArguments(r)["app"]
		f.mu.Lock()
		defer f.mu.Unlock()
		if !slices.ContainsFunc(f.running, func(app protocol.App) bool { return !app.Source && app.Name == name }) {
			http.NotFound(w, r)
			return
		}
		installationtest.WriteJSON(w, json.RawMessage(servedContract))
	})
	h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolDeleteSession}, map[string]string{"session": buildSessionName},
		func(w http.ResponseWriter, r *http.Request) {
			if installationtest.ToolName(r) == protocol.ToolGetSession {
				installationtest.WriteJSON(w, session)
				return
			}
			f.mu.Lock()
			f.deleted++
			f.mu.Unlock()
			installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
		})
	h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/build", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.PathValue("id") != buildSessionName {
			t.Errorf("build request for %s: %v", r.PathValue("id"), err)
			return
		}
		call := buildCall{app: r.PathValue("app"), files: overlayEntries(t, body)}
		if err := errors.Join(json.Unmarshal(call.files[runtimecontract.PlanFile], &call.plan),
			json.Unmarshal(call.files[runtimecontract.BuildFile], &call.build)); err != nil {
			t.Error(err)
		}
		for _, arg := range call.build.Run {
			if strings.HasPrefix(arg, ".holon/") && call.files[arg] == nil {
				t.Errorf("build of %s runs %s, which its overlay lacks", call.app, arg)
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		f.mu.Unlock()
		reply := runtimecontract.BuildReply{Ran: cmp.Or(f.contractRan, &runtimecontract.Ran{Stdout: servedContract})}
		if call.build.Freeze != nil {
			if f.duringFreeze != nil {
				f.duringFreeze()
			}
			if f.failure != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, f.failure)
				return
			}
			reply.Ran, reply.Image = cmp.Or(f.checkRan, &runtimecontract.Ran{}), h.registry.addFrozenImage(call.app, f.base).String()
		}
		installationtest.WriteJSON(w, reply)
	})
	return f
}

func (r *imageRegistry) addFrozenImage(app string, base digest.Digest) digest.Digest {
	image := ocispec.Image{Platform: ocispec.Platform{OS: "linux", Architecture: "amd64"}, Config: ocispec.ImageConfig{WorkingDir: "/app/source"}}
	var layers []ocispec.Descriptor
	for _, layer := range []string{"dependencies", "source"} {
		data := []byte(layer + " of " + app)
		layers = append(layers, ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayerZstd, Digest: digest.FromBytes(data), Size: int64(len(data))})
		r.mu.Lock()
		r.items["holon/upload/"+app+"/blobs/"+digest.FromBytes(data).String()] = registryItem{data: data}
		r.mu.Unlock()
		image.RootFS.DiffIDs = append(image.RootFS.DiffIDs, digest.FromString("tar "+string(data)))
	}
	config, _ := json.Marshal(image)
	configDescriptor := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, config)
	manifest, _ := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, Config: configDescriptor, Layers: layers,
		Annotations: map[string]string{ocispec.AnnotationBaseImageDigest: base.String()},
	})
	manifestDigest := digest.FromBytes(manifest)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items["holon/upload/"+app+"/blobs/"+configDescriptor.Digest.String()] = registryItem{data: config}
	r.items["holon/upload/"+app+"/manifests/"+manifestDigest.String()] = registryItem{mediaType: ocispec.MediaTypeImageManifest, data: manifest}
	return manifestDigest
}

func addTestBase(t *testing.T, registry *imageRegistry) digest.Digest {
	t.Helper()
	child := addTestImage(t, registry, "amd64", ocispec.ImageConfig{
		User: "10001:10001", WorkingDir: "/app", Entrypoint: []string{"/holon-mcp-runtime"},
		Env:    []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/app", "HOLON_RELOAD_DIR=/app/source"},
		Labels: map[string]string{"base": "development"},
	}, map[string][]byte{"holon-mcp-runtime": []byte("runtime")})
	index := addTestIndex(registry, child)
	registry.copyRepo("source", protocol.BaseRepository)
	return index.Digest
}

func assembledImage(t *testing.T, registry *imageRegistry, image string) (ocispec.Index, ocispec.Manifest, ocispec.Image) {
	t.Helper()
	repository, reference, _ := strings.Cut(image, "@")
	var index ocispec.Index
	registry.unmarshal(t, strings.TrimPrefix(repository, "registry.example/")+"/manifests/"+reference, &index)
	manifest, config := preparedConfig(t, registry, repository+"@"+index.Manifests[0].Digest.String())
	return index, manifest, config
}

func TestSourceRejectsEscapingSymlinks(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	testfiles.Write(t, outside, map[string]string{"file": ""})
	must(t, os.Symlink(filepath.Join(outside, "file"), filepath.Join(root, "outside")))
	_, _, err := prepareManifestTypes(t.Context(), manifestSpec{Apps: []manifestApp{{Name: "alpha", Path: root}}}, buildOptions{}, "", nil)
	assertErr(t, err, "symlink escapes application")
}

func TestRegistryPackagesImportOnTheServer(t *testing.T) {
	access := &protocol.AppAccess{Server: &protocol.AccessRule{}}
	refSpec := protocol.RegistryRef{Name: "com.example/echo", Version: "1.0.0"}
	app := manifestApp{Name: "echo", source: typegen.Registry(refSpec), resolved: resolvedApp{
		App: protocol.App{Name: "echo", Access: access},
		descriptor: &mcpregistry.Descriptor{
			Name: refSpec.Name, Version: refSpec.Version, Description: "Echo tools", Packages: []mcpregistry.Package{{
				RegistryType: "npm", Identifier: "echo", Version: "1.2.3", Transport: mcpregistry.Transport{Type: "stdio"},
				Environment: []mcpregistry.DescriptorInput{{Name: "API_TOKEN", InputFields: mcpregistry.InputFields{IsSecret: true, IsRequired: true}}},
				PackageArguments: []mcpregistry.DescriptorInput{
					{Type: "named", Name: "--workspace", InputFields: mcpregistry.InputFields{IsRequired: true}},
					{Type: "named", Name: "--api-key", InputFields: mcpregistry.InputFields{IsRequired: true, IsSecret: true}},
				},
			}},
		},
	}}
	must(t, resolveApp(&app))
	manifest := manifestSpec{Apps: []manifestApp{app}}
	ref := protocol.AppBuildRef{Repository: "holon/importer/echo", ArtifactDigest: "sha256:" + strings.Repeat("a", 64)}
	image := "registry.example/holon/importer/echo@sha256:" + strings.Repeat("b", 64)
	for _, phase := range []string{"Succeeded", "Failed", "Running"} {
		t.Run(phase, func(t *testing.T) {
			h := newRunHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h.control.Handle([]string{protocol.ToolImportRegistryPackage}, nil, func(w http.ResponseWriter, r *http.Request) {
				installationtest.AssertOrigin(t, r, "dev."+h.baseHost)
				input := decodeJSON[protocol.ImportRegistryPackageRequest](t, r)
				if input.App != "echo" || input.Registry.Name != "com.example/echo" || input.Registry.Version != "1.0.0" ||
					!reflect.DeepEqual(input.Registry.Package, &protocol.PackageSelection{RegistryType: "npm", Identifier: "echo"}) {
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
				if input := decodeJSON[protocol.AppBuildRef](t, r); input != ref {
					t.Errorf("resolve build = %+v", input)
				}
				installationtest.WriteJSON(w, protocol.ResolvedAppBuild{AppBuildRef: ref, Image: image, BuildRecord: protocol.BuildRecord{Runtime: protocol.BuildRuntime{Port: 8080}}})
			})
			h.start(t)
			manager, err := NewClient(t.Context(), h.run.Auth)
			must(t, err)
			shipped, err := shipApps(ctx, manifest, nil, buildOptions{manager: manager, host: protocol.DevHost})
			switch phase {
			case "Failed":
				assertErr(t, err, "native-package runs an install script")
			case "Running":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation = %v", err)
				}
			default:
				want := []protocol.App{{
					Name: "echo", Access: access, Image: image, Port: 8080,
					Args: []protocol.Template{"--workspace={WORKSPACE}", "--api-key={API_KEY}"},
					Env:  map[string]protocol.Input{"API_TOKEN": {IsSecret: true, IsRequired: true}, "WORKSPACE": {IsRequired: true}, "API_KEY": {IsRequired: true, IsSecret: true}},
				}}
				if diff := gocmp.Diff(want, shipped.declarations(), cmpopts.EquateEmpty()); err != nil || diff != "" {
					t.Fatalf("deployed apps: %v (-want +got):\n%s", err, diff)
				}
			}
		})
	}
}

func TestDeployTypesCallsToAppsOnTheInstallation(t *testing.T) {
	t.Parallel()
	var built typegen.Served
	must(t, json.Unmarshal([]byte(servedContract), &built))
	pinned, err := built.Document("pokeapi")
	must(t, err)
	for _, test := range []struct {
		name, contract, want        string
		status                      int
		untyped, deployed, declared bool
	}{
		{name: "an app the deployment runs is read however long its catalog", contract: strings.Replace(servedContract, `"name":"lookup"`, `"name":"lookup","description":"`+strings.Repeat("a", maxHTTPBody)+`"`, 1), deployed: true},
		{name: "a contract that changed on the installation stops the deployment", contract: strings.Replace(servedContract, `"lookup"`, `"search"`, 1), deployed: true, want: "pokeapi has changed the typed contract expected by checkout"},
		{name: "an app in neither place stops the deployment of a caller that types no calls to it", status: http.StatusNotFound, untyped: true, want: "pokeapi is neither an app in this project nor on the installation"},
		{name: "an app the deployment runs is not read when the caller types no calls to it", status: http.StatusNotFound, untyped: true, deployed: true},
		{name: "a contract the deployer cannot read does not stop the deployment", status: http.StatusForbidden, deployed: true},
		{name: "a remote the deployment names never stops the deployment of a caller built against it", declared: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t)
			document := withHolonMeta(descriptorDocument("checkout"), map[string]any{"requires": map[string]any{"pokeapi": map[string]any{"url": "https://pokeapi.example/mcp"}}})
			metadata := &typegen.Metadata{Identity: typegen.Identity{Name: document["name"].(string), Version: document["version"].(string)}, Requires: map[string]string{"pokeapi": pinned.Digest}}
			documents := map[string]*typegen.Document{pinned.Digest: pinned}
			if test.untyped {
				metadata.Requires, documents = nil, nil
			}
			production := protocol.SessionResponse{
				Name: protocol.ProductionName, UID: "production-uid", Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			}
			if test.deployed {
				production.Apps = []protocol.App{{Name: "pokeapi", Remote: &protocol.Remote{URL: "https://pokeapi.example/mcp"}}}
			}
			image := strings.TrimPrefix(h.registryServer.URL, "https://") + "/checkout"
			repository, err := imageRepository(image, "", h.registryServer.Client())
			must(t, err)
			artifact, ownDigest, err := pushTypeMetadata(t.Context(), repository, metadata, documents)
			must(t, err)
			platform := addTestImage(t, h.registry, "amd64", ocispec.ImageConfig{}, nil)
			h.registry.copyRepo("source", repository.Reference.Repository)
			index, err := oras.PushBytes(t.Context(), repository, ocispec.MediaTypeImageIndex,
				ociimage.IndexBytes("", []ocispec.Descriptor{platform, artifact}, map[string]string{ociimage.DigestAnnotation: ownDigest}))
			must(t, err)
			document["packages"].([]any)[0].(map[string]any)["identifier"] = image + "@" + index.Digest.String()
			catalog := descriptorRegistry(t, document)
			args := []string{"deploy", "checkout=" + catalog.Registry + "/v0.1/servers/" + url.PathEscape(catalog.Name) + "/versions/" + catalog.Version}
			if test.declared {
				args = append(args, "pokeapi=https://pokeapi.example/mcp")
			}
			h.anonymous("")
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
			h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": protocol.ProductionName},
				func(w http.ResponseWriter, r *http.Request) {
					if installationtest.ToolName(r) == protocol.ToolUpdateSession && !test.declared {
						if apps := decodeJSON[protocol.UpdateSessionRequest](t, r).Desired.Apps; len(apps) != 1 || apps[0].Name != "checkout" {
							t.Errorf("updated apps = %+v, want only checkout", apps)
						}
					}
					installationtest.WriteJSON(w, production)
				})
			h.start(t)
			assertErr(t, executeCommand(t.Context(), args, nil, nil, h.run), test.want)
		})
	}
}

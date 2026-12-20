//go:build docker

package installation

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/images/archive"
	contentlocal "github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/oci"

	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

func TestDockerTransportContract(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "server")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", binary, "./testdata/mcp")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+runtime.GOARCH)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %v\n%s", err, output)
	}
	payload, err := os.ReadFile(binary)
	must(t, err)
	registry, server := buildRegistry(t)
	source := addTestImage(t, registry, runtime.GOARCH, ocispec.ImageConfig{Entrypoint: []string{"/server"}}, map[string][]byte{"server": payload})
	host := strings.TrimPrefix(server.URL, "https://")
	document := descriptorDocument("echo")
	pkg := document["packages"].([]any)[0].(map[string]any)
	pkg["identifier"], pkg["transport"] = host+"/source@"+source.Digest.String(), map[string]any{"type": "stdio"}
	pkg["packageArguments"] = []any{
		map[string]any{"type": "named", "name": "--project", "isRequired": true},
		map[string]any{"type": "named", "name": "--token", "isRequired": true, "isSecret": true},
		map[string]any{"type": "named", "name": "--optional", "isSecret": true},
		map[string]any{"type": "named", "name": "--empty"},
		map[string]any{"type": "positional", "value": "fixed"},
	}
	catalog := descriptorRegistry(t, document)
	manifest, err := resolveManifestGraph(t.Context(), manifestSpec{Apps: []manifestApp{{Name: "echo", source: typegen.Registry(catalog)}}})
	must(t, err)
	grant := protocol.UploadGrant{Registry: host, Grant: "grant-secret", Repositories: map[string]string{"echo": "holon/upload/echo"}}
	shipped, err := shipApps(t.Context(), manifest, &imageUpload{grant: grant, client: server.Client()}, buildOptions{
		HTTPClient: server.Client(), manager: &Client{origin: "https://holon.example"}, Env: []string{"DOCKER_CONFIG=" + t.TempDir()},
	})
	must(t, err)
	apps := shipped.declarations()
	repository, err := imageRepository(host+"/holon/upload/echo", grant.Grant, server.Client())
	must(t, err)
	descriptor, err := repository.Resolve(t.Context(), apps[0].Image)
	must(t, err)
	image := "holon-bridge-contract:" + descriptor.Digest.Encoded()
	loadDockerImage(t, repository, descriptor, image)
	runArgs := []string{
		"run", "--platform", "linux/" + runtime.GOARCH, "--detach", "--read-only", "--user", "10001:10001", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--tmpfs", "/tmp:rw,nosuid,nodev,size=16m", "-p", "127.0.0.1::3000",
	}
	if !apps[0].Env["PROJECT"].IsRequired || !apps[0].Env["TOKEN"].IsRequired || !apps[0].Env["TOKEN"].IsSecret {
		t.Fatalf("declared env = %+v", apps[0].Env)
	}
	configured := map[string]string{"PROJECT": "two words; $(no-shell)", "TOKEN": "runtime-secret", "EMPTY": ""}
	for name := range apps[0].Env {
		if value, ok := configured[name]; ok {
			runArgs = append(runArgs, "--env", name+"="+value)
		}
	}
	runArgs = append(runArgs, image)
	for _, arg := range apps[0].Args {
		if expanded, complete := protocol.Expand(arg, func(name string) (string, bool) {
			if _, declared := apps[0].Env[name]; !declared {
				return "", false
			}
			value, present := configured[name]
			return value, present
		}); complete {
			runArgs = append(runArgs, expanded)
		}
	}
	container := dockerTest(t, runArgs...)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if t.Failed() {
			logs, _ := exec.CommandContext(ctx, "docker", "logs", container).CombinedOutput()
			t.Log(string(logs))
		}
		_ = exec.CommandContext(ctx, "docker", "rm", "--force", container).Run()
	})
	address := dockerTest(t, "port", container, "3000/tcp")
	endpoint := "http://" + address + "/mcp"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var session *mcp.ClientSession
	for {
		var err error
		if session, err = mcp.NewClient(&mcp.Implementation{Name: "contract", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint}, nil); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("not ready: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"value": "hello"}})
	if err != nil || result.IsError {
		t.Fatalf("echo: %#v %v", result, err)
	}
	if diff := cmp.Diff(map[string]any{
		"value": "hello", "token": "runtime-secret",
		"arguments": []any{"--project=two words; $(no-shell)", "--token=runtime-secret", "--empty=", "fixed"},
	}, result.StructuredContent); diff != "" {
		t.Fatalf("session configuration (-want +got):\n%s", diff)
	}
}

func loadDockerImage(t *testing.T, source content.ReadOnlyStorage, descriptor ocispec.Descriptor, tag string) {
	t.Helper()
	root := t.TempDir()
	layout, err := oci.NewWithContext(t.Context(), root)
	must(t, err)
	must(t, oras.CopyGraph(t.Context(), source, layout, descriptor, oras.DefaultCopyGraphOptions))
	store, err := contentlocal.NewStore(root)
	must(t, err)
	filename := filepath.Join(t.TempDir(), "image.tar")
	file, err := os.Create(filename)
	must(t, err)
	must(t, archive.Export(t.Context(), store, file, archive.WithManifest(descriptor, "docker.io/library/"+tag)))
	must(t, file.Close())
	t.Log(dockerTest(t, "load", "--input", filename))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = commandenv.RunStreaming(ctx, "", "docker", []string{"image", "rm", tag}, nil, io.Discard, io.Discard)
	})
}

func dockerTest(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	var output strings.Builder
	if err := commandenv.RunStreaming(ctx, "", "docker", args, nil, &output, os.Stderr); err != nil {
		t.Fatalf("docker %v: %v\n%s", args, err, output.String())
	}
	return strings.TrimSpace(output.String())
}

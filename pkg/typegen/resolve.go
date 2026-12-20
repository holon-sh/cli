package typegen

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/om"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
)

// ResolveDocument returns one source's contract document without writing anything.
func ResolveDocument(ctx context.Context, source Source, options Options) (*Document, error) {
	o := options.defaults()
	switch server := source.Server.(type) {
	case Path:
		prepared, err := prepareSource(server)
		if err == nil {
			_, err = SnapshotSource(prepared.origin, prepared.origin, "")
		}
		if err != nil {
			return nil, err
		}
		if prepared.language() == "go" {
			return nil, fmt.Errorf("%s: Go server contracts are not statically extracted", server)
		}
		if err := extractSources(ctx, []*preparedSource{prepared}, o, false); err != nil {
			return nil, err
		}
		return NewDocument(prepared.metadata)
	case Registry:
		return resolveRegistry(ctx, server, o)
	case Endpoint:
		return liveContract(ctx, string(server), nil, endpointClient(source.Alias, server, o))
	case OpenAPI:
		return compileOpenAPI(ctx, server)
	}
	return source.Server.(*Document), nil
}

// Connect opens an MCP session with a source's running server: an endpoint, or a registry version's
// streamable-http remote.
func Connect(ctx context.Context, source Source, options Options) (*mcp.ClientSession, error) {
	o := options.defaults()
	location, client := "", o.HTTPClient
	switch server := source.Server.(type) {
	case Endpoint:
		location, client = string(server), endpointClient(source.Alias, server, o)
	case Registry:
		d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(server))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", server, err)
		}
		if location = d.StreamableRemote(); location == "" {
			return nil, fmt.Errorf("%s publishes no streamable-http remote to connect to", server)
		}
		fmt.Fprintf(o.Stderr, "%s: connecting to its remote %s\n", server, location)
	}
	session := *client
	session.Timeout = 0
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	return dial(ctx, location, &session)
}

func dial(ctx context.Context, location string, client *http.Client) (*mcp.ClientSession, error) {
	if err := mcpregistry.ValidateEndpoint(location); err != nil {
		return nil, err
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "0.0.1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{Extensions: clientExtensions}})
	if err := mcp.AddSendingCustomMethod[*listEventsParams, *listEventsResult](c, "events/list"); err != nil {
		return nil, err
	}
	session, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: location, HTTPClient: client, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", location, err)
	}
	return session, nil
}

func compileOpenAPI(ctx context.Context, path OpenAPI) (*Document, error) {
	data, err := os.ReadFile(string(path))
	if err != nil {
		return nil, err
	}
	compiled, err := om.Compile(ctx, om.OpenAPI{Data: data})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	server, options, err := compiled.Document.Implementation()
	if err != nil {
		return nil, err
	}
	contract, err := listCatalog(options.Capabilities, func(string) ([]json.RawMessage, error) {
		return paged(func(cursor string) (any, error) { return compiled.Document.Tools(cursor) })
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return NewDocument(&Metadata{Identity: Identity{Name: server.Name, Version: cmp.Or(server.Version, unversioned)}, Schema: contract})
}

func endpointClient(alias string, location Endpoint, o Options) *http.Client {
	endpoint, _ := url.Parse(string(location))
	transport := &endpointTransport{RoundTripper: cmp.Or(o.HTTPClient.Transport, http.DefaultTransport), origin: endpoint.Scheme + "://" + endpoint.Host, resource: string(location), signIn: o.SignIn}
	if alias != "" {
		transport.variable = strings.TrimSuffix(protocol.DependencyEnvName(alias), "_URL") + "_TOKEN"
		transport.token = cmp.Or(commandenv.Value(o.Env, transport.variable), os.Getenv(transport.variable))
	}
	client := *o.HTTPClient
	client.Transport = transport
	return &client
}

type endpointTransport struct {
	http.RoundTripper
	origin, resource, variable string
	signIn                     SignIn
	mu                         sync.Mutex
	token                      string
	refusal                    error
}

func (t *endpointTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	token, refusal := t.token, t.refusal
	t.mu.Unlock()
	if refusal != nil {
		return nil, refusal
	}
	response, err := t.send(request, token)
	if err != nil || !refused(response) {
		return response, err
	}
	from := t.variable
	if token == "" && t.signIn != nil {
		if token, err = t.signIn(request.Context(), t.resource); err != nil {
			return nil, t.refuse(err)
		}
		if token != "" {
			from = "signing in"
			t.mu.Lock()
			t.token = token
			t.mu.Unlock()
			retry := request.Clone(request.Context())
			if request.GetBody != nil {
				if retry.Body, err = request.GetBody(); err != nil {
					return nil, err
				}
			}
			if response, err = t.send(retry, token); err != nil || !refused(response) {
				return response, err
			}
		}
	}
	hint := "if it needs a token, write ALIAS=URL and set ALIAS_MCP_TOKEN"
	switch {
	case token != "":
		hint = "the token came from " + from
	case t.variable != "":
		hint = "if it needs a token, set " + t.variable
	}
	return nil, t.refuse(fmt.Errorf("server refused the request with HTTP %d; %s", response.StatusCode, hint))
}

func (t *endpointTransport) refuse(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refusal = err
	return err
}

func (t *endpointTransport) send(request *http.Request, token string) (*http.Response, error) {
	response, err := t.RoundTripper.RoundTrip(clientutil.Bearer(request, t.origin, token))
	if err == nil && refused(response) {
		_ = response.Body.Close()
	}
	return response, err
}

func refused(r *http.Response) bool {
	return r.StatusCode == http.StatusUnauthorized || r.StatusCode == http.StatusForbidden
}

func resolveRegistry(ctx context.Context, ref Registry, o Options) (*Document, error) {
	label := ref.String()
	d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(ref))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	identity := Identity{Name: d.Name, Version: d.Version}
	for _, pkg := range d.Packages {
		if pkg.RegistryType != "oci" {
			continue
		}
		metadata, err := resolveTypeMetadata(ctx, pkg.Identifier, o)
		if err != nil {
			return nil, fmt.Errorf("%s: package %s: %w", label, pkg.Identifier, err)
		}
		if metadata == nil {
			break
		}
		if metadata.Identity != identity {
			return nil, fmt.Errorf("%s: its contract document belongs to %s", label, metadata.Identity)
		}
		return metadata, nil
	}
	if remote := d.StreamableRemote(); remote != "" {
		metadata, err := liveContract(ctx, remote, &identity, o.HTTPClient)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", label, err)
		}
		return metadata, nil
	}
	return nil, fmt.Errorf("%s publishes neither an OCI package with a contract nor a streamable-http remote", label)
}

func liveContract(ctx context.Context, location string, identity *Identity, client *http.Client) (*Document, error) {
	own, cancel := context.WithCancel(ctx)
	defer cancel()
	session, err := dial(own, location, client)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	initialized := session.InitializeResult()
	contract, err := listCatalog(initialized.Capabilities, func(method string) ([]json.RawMessage, error) {
		return paged(func(cursor string) (any, error) {
			switch method {
			case "tools/list":
				return session.ListTools(own, &mcp.ListToolsParams{Cursor: cursor})
			case "resources/list":
				return session.ListResources(own, &mcp.ListResourcesParams{Cursor: cursor})
			}
			return mcp.CallCustomMethod[*listEventsParams, *listEventsResult](own, session, method, &listEventsParams{Cursor: cursor})
		})
	})
	if err != nil {
		return nil, err
	}
	if identity != nil {
		return NewDocument(&Metadata{Identity: *identity, Schema: contract})
	}
	info := cmp.Or(initialized.ServerInfo, &mcp.Implementation{})
	if info.Name == "" {
		return nil, fmt.Errorf("%s: the server does not report its name; give the client an alias", location)
	}
	document, err := NewDocument(&Metadata{Identity: Identity{Name: info.Name, Version: cmp.Or(info.Version, unversioned)}, Schema: contract})
	if err != nil {
		return nil, fmt.Errorf("%s: %w; give the client an alias", location, err)
	}
	return document, nil
}

// DockerCredential looks registry credentials up in the Docker config, by the host being contacted.
func DockerCredential(env []string) (auth.CredentialFunc, error) {
	env = commandenv.Environ(env)
	configDir := commandenv.Value(env, "DOCKER_CONFIG")
	if configDir == "" {
		home := commandenv.Value(env, "HOME")
		if home == "" {
			var err error
			if home, err = os.UserHomeDir(); err != nil {
				return nil, err
			}
		}
		configDir = filepath.Join(home, ".docker")
	}
	store, err := credentials.NewStore(filepath.Join(configDir, "config.json"), credentials.StoreOptions{})
	if err != nil {
		return nil, fmt.Errorf("read source registry credentials: %w", err)
	}
	return credentials.Credential(store), nil
}

// ReadDocument reads an image index's contract annotation, then the named blob.
func ReadDocument(ctx context.Context, repository *remote.Repository, descriptor ocispec.Descriptor) (*Document, error) {
	if !ociimage.IsIndexType(descriptor.MediaType) {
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
	named, err := ociimage.Parse(image)
	if err != nil {
		return nil, err
	}
	repository, err := remote.NewRepository(named.Name())
	if err != nil {
		return nil, err
	}
	credential, err := DockerCredential(o.Env)
	if err != nil {
		return nil, err
	}
	repository.Client = &auth.Client{Client: o.HTTPClient, Cache: auth.NewCache(), Credential: credential}
	descriptor, err := repository.Resolve(ctx, image)
	if err != nil {
		return nil, fmt.Errorf("resolve dependency contract for %s: %w", image, err)
	}
	return ReadDocument(ctx, repository, descriptor)
}

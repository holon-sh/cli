package typegen

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/mcpcontract"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/om"
	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ResolveDocument returns one source's contract document without writing anything: a path source
// is extracted by running its server, a registry or endpoint source is fetched, an OpenAPI document
// is compiled, and a supplied document is returned as it is.
func ResolveDocument(ctx context.Context, source Source, options Options) (*Document, error) {
	o := options.defaults()
	switch server := source.Server.(type) {
	case Path:
		prepared, err := prepareSource("source", server)
		if err != nil {
			return nil, err
		}
		if prepared.language == "go" {
			return nil, fmt.Errorf("%s: Go server contracts are not statically extracted", server)
		}
		root, err := os.MkdirTemp("", "holon-types-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(root)
		// Printing a contract is how a committed one is regenerated, so a stale file is not an error here.
		if err := extractSources(ctx, root, []*preparedSource{prepared}, o, false); err != nil {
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

// compileOpenAPI is the contract of the tools om serves for the OpenAPI document at path, under the
// name and version om serves it with.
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
	identity := mcpcontract.Identity{Name: server.Name, Version: cmp.Or(server.Version, unversioned)}
	return NewDocument(&mcpcontract.Metadata{Identity: identity, Schema: contract})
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
	origin   string
	resource string
	variable string
	signIn   SignIn

	mu      sync.Mutex
	token   string
	refusal error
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

func refused(response *http.Response) bool {
	return response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden
}

// resolveRegistry fetches a registry record, then its first OCI package's
// contract document or its first streamable-http remote's schemas.
// A package error is an error; a package without a contract artifact falls through to the remote.
func resolveRegistry(ctx context.Context, ref Registry, o Options) (*Document, error) {
	label := ref.String()
	d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(ref))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	identity := d.Identity()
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
			return nil, fmt.Errorf("%s: its contract document belongs to %s@%s", label, metadata.Identity.Name, metadata.Identity.Version)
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

// liveContract initializes an MCP session and retrieves its advertised schemas. With a nil identity
// the server's own serverInfo names the contract; a registry source supplies its record's identity.
// MCP allows an empty serverInfo version, which SDKs report for a server that does not set one.
// It talks to the server under a context of its own that ends with ctx: go-sdk takes the protocol
// version of an MCP request it serves from the context, which a listing made inside a tool call
// would otherwise send.
func liveContract(ctx context.Context, location string, identity *mcpcontract.Identity, client *http.Client) (*Document, error) {
	own, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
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
		return NewDocument(&mcpcontract.Metadata{Identity: *identity, Schema: contract})
	}
	info := cmp.Or(initialized.ServerInfo, &mcp.Implementation{})
	err = errors.New("the server does not report its name")
	var document *Document
	if info.Name != "" {
		document, err = NewDocument(&mcpcontract.Metadata{Identity: mcpcontract.Identity{Name: info.Name, Version: cmp.Or(info.Version, unversioned)}, Schema: contract})
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w; give the client an alias", location, err)
	}
	return document, nil
}

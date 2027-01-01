package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/spf13/cobra"
)

func newPublish() *cobra.Command {
	var registry, remote string
	cmd := &cobra.Command{
		Use: "publish IMAGE [URL]", Short: "Publish an app's image to the MCP Registry",
		Long: "Publish IMAGE, which docker built and pushed, to the MCP Registry. It signs in as the GitHub Actions job it runs in, which needs the permission id-token: write.\n\n" +
			"URL is the MCP endpoint of a running container of IMAGE, http://127.0.0.1:3000/mcp by default. The app there says what the registry lists: its name, version, description, settings and what else its MCP constructor declares. The registry also lists the job's repository if that is public. holon publish stores the contract of the app's functions with IMAGE.\n\n" +
			"Run it in the app's folder. If that has a server.json, the registry lists what the file declares instead, with IMAGE as its oci package.",
		Example: `  # Tag the commit, then publish the image that runs on port 3000. An app with a server.json has its version there
  version=$(holon types generate --contract http://127.0.0.1:3000/mcp | jq -r .identity.version)
  git push origin "HEAD:refs/tags/v$version"
  holon publish ghcr.io/acme/orders/app@sha256:...

  # List a public endpoint of the app beside its image
  holon publish ghcr.io/acme/orders/app@sha256:... --remote https://acme.example/mcp/orders`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, contract, err := typegen.Running(cmd.Context(), ".", cmp.Or(cmd.Flags().Arg(1), "http://127.0.0.1:3000/mcp"))
			if err != nil {
				return err
			}
			if _, err := mcpregistry.SelectPackage(app, protocol.PackageSelection{RegistryType: "oci"}); err != nil {
				return fmt.Errorf("server.json must have one oci package, which IMAGE becomes: %w", err)
			}
			server, err := os.ReadFile("server.json")
			switch {
			case err == nil && remote != "":
				err = errors.New("the registry lists the remotes of server.json: add the endpoint there, and leave out --remote")
			case errors.Is(err, os.ErrNotExist):
				server, err = describe(app, remote)
			}
			var image string
			if err == nil {
				image, err = typegen.AddDocument(cmd.Context(), args[0], contract, nil)
			}
			if err == nil {
				err = mcpregistry.Publish(cmd.Context(), registry, server, image)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&registry, "registry", protocol.MCPRegistryOrigin, "URL of the MCP Registry")
	cmd.Flags().StringVar(&remote, "remote", "", "HTTPS URL of a public MCP endpoint of the app, for the registry to list beside IMAGE")
	return cmd
}

// describe returns the server.json of app, with its public endpoint remote if it has one, and with the repository of the GitHub
// Actions job that this runs in if that is public.
func describe(app *mcpregistry.Descriptor, remote string) ([]byte, error) {
	if remote != "" {
		if _, err := protocol.RemoteURL(remote); err != nil {
			return nil, fmt.Errorf("--remote must be an HTTPS URL with a public domain name: %w", err)
		}
		app.Remotes = []mcpregistry.Transport{{Type: "streamable-http", URL: remote}}
	}
	var event struct {
		Repository struct {
			Private *bool
			URL     string `json:"html_url"`
		}
	}
	data, _ := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if json.Unmarshal(data, &event) == nil && event.Repository.Private != nil && !*event.Repository.Private {
		app.Repository.URL, app.Repository.Source = event.Repository.URL, "github"
	}
	return app.Document()
}

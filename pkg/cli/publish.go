package cli

import (
	"cmp"
	"fmt"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/spf13/cobra"
)

func newPublish() *cobra.Command {
	var registry string
	cmd := &cobra.Command{
		Use: "publish IMAGE [URL]", Short: "Publish an app's image to the MCP Registry",
		Long: "Publish IMAGE, which docker built and pushed, to the MCP Registry, and print the version it has there. It signs in as the GitHub Actions job it runs in, which needs the permission id-token: write.\n\n" +
			"URL is the MCP endpoint of a running container of IMAGE, http://127.0.0.1:3000/mcp by default. The app there says what the registry lists: its name, version, description, settings and what else its MCP constructor declares. holon publish stores the contract of its functions with IMAGE.",
		Example: `  # Publish the image that runs on port 3000, then tag its commit
  version=$(holon publish ghcr.io/acme/orders/app@sha256:...)
  git push origin "HEAD:refs/tags/v$version"`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, contract, err := typegen.Running(cmd.Context(), cmp.Or(cmd.Flags().Arg(1), "http://127.0.0.1:3000/mcp"))
			if err == nil {
				app.Packages[0].Identifier, err = typegen.AddDocument(cmd.Context(), args[0], contract, nil)
			}
			if err == nil {
				err = mcpregistry.Publish(cmd.Context(), registry, app)
			}
			if err == nil {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), app.Version)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&registry, "registry", protocol.MCPRegistryOrigin, "URL of the MCP Registry")
	return cmd
}

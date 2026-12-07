package installation

import (
	"fmt"
	"io"
	"slices"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/holon-sh/protocol"
)

func newRegistriesCommand(config *commandConfig) *cobra.Command {
	return commandGroup("registries", "Choose the MCP registries that list production apps",
		&cobra.Command{
			Use:   "get APP",
			Short: "Show the MCP registries that list a production app",
			Example: `  # Where an app is listed, under which name and version
  holon registries get weather`,
			Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				_, targets, err := sessionApps(cmd, config, protocol.ProductionName, args[0])
				if err != nil {
					return err
				}
				return writeListings(cmd.OutOrStdout(), targets[0].session, args[0])
			},
		},
		&cobra.Command{
			Use:   "set APP [REGISTRY...]",
			Short: "List a production app in exactly these MCP registries, or in none",
			Example: `  # List an app that needs sign-in in the official MCP Registry
  holon registries set orders https://registry.modelcontextprotocol.io

  # List an app in no registry
  holon registries set demo`,
			Args: cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return setRegistries(cmd, config, args[0], args[1:])
			},
		},
		&cobra.Command{
			Use:   "delete APP",
			Short: "List a production app where the installation lists its public apps",
			Example: `  # Return an app to the installation's registries if it is public
  holon registries delete orders`,
			Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return setRegistries(cmd, config, args[0], nil)
			},
		},
	)
}

func setRegistries(cmd *cobra.Command, config *commandConfig, name string, registries []string) error {
	if err := protocol.ValidateRegistries(registries); err != nil {
		return err
	}
	manager, targets, err := sessionApps(cmd, config, protocol.ProductionName, name)
	if err != nil {
		return err
	}
	app := protocol.WritableApps([]protocol.App{targets[0].app})[0]
	app.Registries = registries
	accepted, err := replaceExecution(cmd.Context(), manager, protocol.ProductionName, targets[0].session, protocol.AppsRequest{Apps: []protocol.App{app}})
	if err != nil {
		return err
	}
	return writeListings(cmd.OutOrStdout(), accepted, name)
}

func writeListings(output io.Writer, session protocol.SessionResponse, app string) error {
	table := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "APP\tNAME\tVERSION\tREGISTRY")
	listing := protocol.Listing{Name: "-", Version: "-", Registries: []string{"-"}}
	if i := slices.IndexFunc(session.Listings, func(listing protocol.Listing) bool { return listing.App == app }); i >= 0 {
		listing = session.Listings[i]
	}
	for _, registry := range listing.Registries {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", app, listing.Name, listing.Version, registry)
	}
	return table.Flush()
}

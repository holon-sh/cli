package installation

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/holon-sh/protocol"
	"github.com/spf13/cobra"
)

func newMemoryCommand(config *commandConfig) *cobra.Command {
	action := func(use, short, example string, args cobra.PositionalArgs) *cobra.Command {
		var environment string
		cmd := subcmd(use, short, example, args, func(cmd *cobra.Command, args []string) error {
			app, memory := args[0], strings.Join(args[1:], "")
			if len(args) == 2 && strings.TrimSuffix(memory, "B") == "" {
				return errors.New("the memory is empty; holon memory delete returns an app to the default")
			}
			if environment != "dev" {
				return fmt.Errorf("production takes its memory from the installation's Helm values, such as --set apps.memory.%s=2Gi", app)
			}
			apply := func(manager *Client, _ []sessionTarget) error {
				input := map[string]string{"app": app}
				if memory != "" {
					input["memory"] = strings.TrimSuffix(memory, "B")
				}
				if err := manager.Call(cmd.Context(), protocol.DevHost, "set_app_memory", input, &struct{}{}); err != nil {
					return err
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s has %s memory in every development session on %s. Sessions that run it restart it.\n",
					app, cmp.Or(memory, "default"), manager.baseURL)
				return err
			}
			if memory == "" {
				// A saved memory outlasts the sessions that ran the app.
				return withClient(cmd, config, func(manager *Client) error { return apply(manager, nil) })
			}
			return withSessionApps(cmd, config, "", app, apply)
		})
		cmd.Long = short + ". It applies to every development session. Production takes its memory from the installation's Helm values."
		cmd.Flags().StringVar(&environment, "env", "dev", "Target environment, only dev")
		return cmd
	}
	return commandGroup("memory", "Manage how much memory each app has",
		action("set APP SIZE", "Set the memory of an app",
			"  # Give an app 1 GiB in every development session\n  holon memory set chat 1GiB",
			cobra.ExactArgs(2)),
		action("delete APP", "Return an app to the default memory",
			"  # Return an app to the default in every development session\n  holon memory delete chat",
			cobra.ExactArgs(1)),
	)
}

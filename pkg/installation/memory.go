package installation

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/holon-sh/cli/internal/clientutil"
)

const (
	// cloudOrigin is fixed, so that no installation can name another place for the caller to sign in and buy memory.
	cloudOrigin = "https://holon.tools"
	cloudMCP    = cloudOrigin + "/mcp/cloud"
)

func newMemoryCommand(config *commandConfig) *cobra.Command {
	action := func(use, short, example string, args cobra.PositionalArgs) *cobra.Command {
		var environment string
		cmd := subcmd(use, short, example, args, func(cmd *cobra.Command, args []string) error {
			app, memory := args[0], strings.Join(args[1:], "")
			if len(args) == 2 && strings.TrimSuffix(memory, "B") == "" {
				return errors.New("the memory is empty; holon memory delete returns an app to the default")
			}
			switch environment {
			case "prod":
				return withClient(cmd, config, func(manager *Client) error { return setProductionMemory(cmd, config, manager, app, memory) })
			case "dev":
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
			}
			return errors.New("--env must be dev or prod")
		})
		cmd.Long = short + ". In development it applies to every session and costs nothing. In production on Holon Cloud, an owner of the " +
			"organization pays for each GiB above the included memory: the command shows the price and asks before it raises the memory. " +
			"The app restarts with its new memory."
		cmd.Flags().StringVar(&environment, "env", "dev", "Target environment: dev or prod")
		return cmd
	}
	return commandGroup("memory", "Manage how much memory each app has",
		action("set APP SIZE", "Set the memory of an app",
			"  # Give an app 1 GiB in every development session\n  holon memory set chat 1GiB\n\n  # Give it 2 GiB in production, on Holon Cloud, in whole GiB\n  holon memory set chat 2GiB --env prod",
			cobra.ExactArgs(2)),
		action("delete APP", "Return an app to the default memory",
			"  # Return an app to the default in every development session\n  holon memory delete chat\n\n  # Return it to the included memory in production\n  holon memory delete chat --env prod",
			cobra.ExactArgs(1)),
	)
}

// setProductionMemory sets the memory on Holon Cloud, which sells it and applies it to the installation.
func setProductionMemory(cmd *cobra.Command, config *commandConfig, manager *Client, app, memory string) error {
	if manager.info.OAuth == nil || !strings.HasPrefix(manager.info.OAuth.TrustURL, cloudOrigin+"/") {
		return fmt.Errorf("%s is not on Holon Cloud; set apps.memory in its Helm values, such as --set apps.memory.%s=2Gi", manager.baseURL, app)
	}
	if manager.machine != nil {
		return errors.New("production memory is billed, so an owner of the organization sets it, signed in as themselves")
	}
	ctx, auth := cmd.Context(), config.Auth
	// The command signs in by itself, since holon login would also select Holon Cloud as the installation.
	auth.Origin, auth.Interactive = cloudOrigin, true
	cloud, err := NewClient(ctx, auth)
	if err != nil {
		return err
	}
	token, err := cloud.bearerToken(ctx, cloudMCP)
	if err != nil {
		return err
	}
	client := *cloud.httpClient
	base := cmp.Or(client.Transport, http.DefaultTransport)
	client.Transport = clientutil.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		return base.RoundTrip(clientutil.Bearer(request, cloudOrigin, token))
	})
	confirm := func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s [y/N] ", request.Params.Message)
		// Reading does not end with the context, which is what an interrupt cancels.
		answered := make(chan string, 1)
		go func() {
			line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			answered <- strings.ToLower(strings.TrimSpace(line))
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case answer := <-answered:
			if answer == "y" || answer == "yes" {
				return &mcp.ElicitResult{Action: "accept"}, nil
			}
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "cli"}, &mcp.ClientOptions{ElicitationHandler: confirm}).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: cloudMCP, HTTPClient: &client, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return err
	}
	defer session.Close()

	var member struct {
		Organizations []struct {
			Organization struct{ ID string }
			Projects     []struct{ ID, Slug, Domain string }
		}
	}
	if err := cloudCall(ctx, session, "list_organizations", struct{}{}, &member); err != nil {
		return err
	}
	var organization, project string
	for _, o := range member.Organizations {
		for _, p := range o.Projects {
			if "https://"+p.Slug+"."+p.Domain == manager.baseURL {
				organization, project = o.Organization.ID, p.ID
			}
		}
	}
	if project == "" {
		return fmt.Errorf("your sign-in on Holon Cloud has no project at %s", manager.baseURL)
	}
	var listed struct {
		Memory *struct {
			Apps []struct {
				ProjectID string `json:"project_id"`
				App       string
				GiB       int
			}
			IncludedGiB int `json:"included_gib"`
			MaxGiB      int `json:"max_gib"`
		}
	}
	if err := cloudCall(ctx, session, "list_app_memory", map[string]string{"organization_id": organization}, &listed); err != nil {
		return err
	}
	if listed.Memory == nil {
		return errors.New("only a paid plan past its trial can add production memory")
	}
	gib := listed.Memory.IncludedGiB
	if memory != "" {
		whole, isGiB := strings.CutSuffix(strings.TrimSuffix(memory, "B"), "Gi")
		if gib, err = strconv.Atoi(whole); !isGiB || err != nil || gib < listed.Memory.IncludedGiB || gib > listed.Memory.MaxGiB {
			return fmt.Errorf("an app gets from %d to %d whole GiB of memory in production, such as 2GiB", listed.Memory.IncludedGiB, listed.Memory.MaxGiB)
		}
	}
	for _, a := range listed.Memory.Apps {
		if a.ProjectID == project && a.App == app {
			input := map[string]any{"project_id": project, "app_name": app, "current_gib": a.GiB, "gib": gib}
			if err := cloudCall(ctx, session, "set_app_memory", input, nil); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s gets %d GiB of memory in production on %s. A change restarts it within a few minutes.\n", app, gib, manager.baseURL)
			return err
		}
	}
	return fmt.Errorf("%s is not an app in production on %s", app, manager.baseURL)
}

func cloudCall(ctx context.Context, session *mcp.ClientSession, tool string, input, output any) error {
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: input})
	if err != nil {
		return err
	}
	if result.IsError {
		text, _ := result.Content[0].(*mcp.TextContent)
		return errors.New(text.Text)
	}
	if output == nil {
		return nil
	}
	data, _ := json.Marshal(result.StructuredContent)
	return json.Unmarshal(data, output)
}

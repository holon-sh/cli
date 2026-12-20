package installation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"

	"github.com/holon-sh/protocol"
)

func writeTable(out io.Writer, header string, rows func(w io.Writer)) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, header)
	rows(table)
	return table.Flush()
}

const everyDevelopmentSession = "Without --env or --session, it acts on the app in every development session that has it."

func newAppCommand(config *commandConfig) *cobra.Command {
	return commandGroup("app", "Inspect and remove deployed apps",
		withScope(&cobra.Command{Use: "list", Short: "List apps with their source, access and egress", Args: cobra.NoArgs,
			Example: scopedExample("List the apps of every development session", "holon app list")},
			func(cmd *cobra.Command, _ []string, scope configurationScope) error {
				manager, err := NewClient(cmd.Context(), config.Auth)
				if err != nil {
					return err
				}
				sessions, err := scopeSessions(cmd.Context(), manager, scope)
				if err != nil {
					return err
				}
				now := config.clock().Now()
				return writeTable(cmd.OutOrStdout(), "SESSION\tEXPIRES\tAPP\tURL\tSOURCE\tACCESS\tEGRESS\tRESTRICTED", func(table io.Writer) {
					for _, session := range sessions {
						expires := expiresIn(session.ExpiresAt, now)
						if len(session.Apps) == 0 {
							_, _ = fmt.Fprintf(table, "%s\t%s\t-\n", session.Name, expires)
							continue
						}
						for _, app := range session.Apps {
							url := "-"
							if i := slices.IndexFunc(session.Endpoints, func(e protocol.SessionEndpoint) bool { return e.Name == app.Name }); i >= 0 {
								url = session.Endpoints[i].URL
							}
							_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", session.Name, expires, app.Name, url,
								appSource(app), accessSummary(app.Access), egressSummary(app), deniedEgress(session, app.Name))
						}
					}
				})
			}),
		withScope(&cobra.Command{Use: "get APP", Short: "Print an app's declaration as YAML", Args: cobra.ExactArgs(1),
			Long:    "Print an app's declaration. " + everyDevelopmentSession,
			Example: scopedExample("Print an app's declaration from every development session", "holon app get chat")},
			func(cmd *cobra.Command, args []string, scope configurationScope) error {
				_, targets, err := sessionApps(cmd, config, scope, args[0])
				if err != nil {
					return err
				}
				for _, target := range targets {
					data, err := yaml.Marshal(struct {
						protocol.App

						EgressRestricted string `json:"egressRestricted,omitempty"`
					}{target.app, deniedEgress(target.session, args[0])})
					if err != nil {
						return err
					}
					if len(targets) > 1 {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "---\n# %s\n", target.label())
					}
					if _, err := cmd.OutOrStdout().Write(data); err != nil {
						return err
					}
				}
				return nil
			}),
		withProgress(withScope(&cobra.Command{Use: "remove APP", Short: "Remove an app from a deployment", Args: cobra.ExactArgs(1),
			Long: "Remove an app. " + everyDevelopmentSession,
			Example: `  # Remove an app from every development session
  holon app remove chat

  # Remove an app from production
  holon app remove chat --env prod

  # Remove an app from one development session
  holon app remove chat --session my-session`},
			func(cmd *cobra.Command, args []string, scope configurationScope) error {
				manager, targets, err := sessionApps(cmd, config, scope, args[0])
				if err != nil {
					return err
				}
				for _, target := range targets {
					accepted, err := target.replace(cmd.Context(), manager, []protocol.App{}, args...)
					if err == nil {
						_, err = waitSessionReady(cmd.Context(), manager, accepted, config.output)
					}
					if err != nil {
						return err
					}
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from %s.\n", args[0], target.label())
				}
				return nil
			}), config, "Done"),
	)
}

func newAccessCommand(config *commandConfig) *cobra.Command {
	var callers []string
	var anyCaller bool
	set := withScope(&cobra.Command{
		Use:   "set APP[/TOOL] public|oauth [SCOPE...]",
		Short: "Replace an app's server rule, or one tool's rule",
		Long: "Replace the server rule of APP, or the rule of APP/TOOL. A tool rule replaces the server rule for that tool. " +
			"The rule keeps the apps that may call it unless --callers or --any-caller names them again. " + everyDevelopmentSession,
		Args: cobra.MinimumNArgs(2),
		Example: `  # Require sign-in for an app in every development session, with or without scopes
  holon access set chat oauth
  holon access set chat oauth app:chat:read

  # Let anyone call an app in production; a development session admits only signed-in developers whatever the rule
  holon access set chat public --env prod

  # Replace the rule of one tool
  holon access set chat/send_message oauth app:chat:write

  # Let only the finance app call agent; --callers '' lets no app call, --any-caller lets every app call
  holon access set agent public --callers finance

  # Production, or one development session
  holon access set chat oauth --env prod
  holon access set chat oauth --session my-session`,
	}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
		rule := protocol.AccessRule{}
		switch {
		case args[1] == "oauth":
			rule.OAuth = &protocol.OAuthRequirement{Scopes: args[2:]}
		case args[1] != "public":
			return errors.New("access must be public or oauth")
		case len(args) > 2:
			return errors.New("public access takes no scopes")
		}
		named := cmd.Flags().Changed("callers") || anyCaller
		if cmd.Flags().Changed("callers") {
			rule.Callers = callers
		}
		return updateAccess(cmd, config, scope, args[0], func(access *protocol.AppAccess, tool string) error {
			replaced := rule
			if tool == "" {
				if !named {
					replaced.Callers = access.Server.Callers
				}
				access.Server = &replaced
				return nil
			}
			if !named {
				replaced.Callers = access.Tools[tool].Callers
			}
			if access.Tools == nil {
				access.Tools = map[string]protocol.AccessRule{}
			}
			access.Tools[tool] = replaced
			return nil
		})
	})
	set.Flags().StringSliceVar(&callers, "callers", nil, "Let only these apps call: APP,...; '' lets no app call")
	set.Flags().BoolVar(&anyCaller, "any-caller", false, "Let every app call")
	set.MarkFlagsMutuallyExclusive("callers", "any-caller")
	return commandGroup("access", "Set the access rules of deployed apps",
		set,
		withScope(&cobra.Command{
			Use:     "delete APP/TOOL",
			Short:   "Delete a tool rule so the tool follows the server rule",
			Args:    cobra.ExactArgs(1),
			Example: scopedExample("Make a tool follow its app's rule again in every development session", "holon access delete chat/send_message"),
		}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
			return updateAccess(cmd, config, scope, args[0], func(access *protocol.AppAccess, tool string) error {
				if tool == "" {
					return errors.New("the server rule cannot be deleted; replace it with holon access set")
				}
				if _, ok := access.Tools[tool]; !ok {
					return fmt.Errorf("%s has no rule", args[0])
				}
				delete(access.Tools, tool)
				return nil
			})
		}),
	)
}

func updateAccess(
	cmd *cobra.Command, config *commandConfig, scope configurationScope, target string,
	change func(access *protocol.AppAccess, tool string) error,
) error {
	name, tool, _ := strings.Cut(target, "/")
	manager, targets, err := sessionApps(cmd, config, scope, name)
	if err != nil {
		return err
	}
	for i, target := range targets {
		app := target.app
		access := *app.Access
		access.Tools = maps.Clone(access.Tools)
		app.Access = &access
		if err := change(app.Access, tool); err != nil {
			return fmt.Errorf("%s: %w", target.label(), err)
		}
		targets[i].app = app
	}
	for _, target := range targets {
		if _, err := target.replace(cmd.Context(), manager, []protocol.App{target.app}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s access in %s: %s\n", name, target.label(), accessSummary(target.app.Access))
	}
	return nil
}

type sessionTarget struct {
	session protocol.SessionResponse
	app     protocol.App
}

func (target sessionTarget) label() string {
	return configurationScope(target.session.Name).label()
}

func (target sessionTarget) replace(ctx context.Context, manager *Client, apps []protocol.App, remove ...string) (protocol.SessionResponse, error) {
	return replaceExecution(ctx, manager, target.session.Name, target.session, protocol.AppsRequest{Apps: protocol.WritableApps(apps)}, remove...)
}

func scopeSessions(ctx context.Context, manager *Client, scope configurationScope) ([]protocol.SessionResponse, error) {
	if scope != "" {
		session, err := manager.Session(ctx, string(scope))
		return []protocol.SessionResponse{session}, err
	}
	var list protocol.Sessions
	err := manager.Call(ctx, protocol.DevHost, protocol.ToolListSessions, struct{}{}, &list)
	return list.Items, err
}

func sessionApps(cmd *cobra.Command, config *commandConfig, scope configurationScope, name string) (*Client, []sessionTarget, error) {
	if !protocol.ValidAppName(name) {
		return nil, nil, fmt.Errorf("invalid app name %q", name)
	}
	manager, err := NewClient(cmd.Context(), config.Auth)
	if err != nil {
		return nil, nil, err
	}
	sessions, err := scopeSessions(cmd.Context(), manager, scope)
	if err != nil {
		return nil, nil, err
	}
	var targets []sessionTarget
	for _, session := range sessions {
		if index := slices.IndexFunc(session.Apps, func(app protocol.App) bool { return app.Name == name }); index >= 0 {
			targets = append(targets, sessionTarget{session, session.Apps[index]})
		}
	}
	if len(targets) == 0 {
		where := "any development session"
		if scope != "" {
			where = scope.label()
		}
		return nil, nil, fmt.Errorf("app %s is not in %s", name, where)
	}
	return manager, targets, nil
}

// expiresIn is how long a development session has left, at least a minute; production never expires.
func expiresIn(expiresAt string, now time.Time) string {
	expiry, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil {
		return "-"
	}
	return strings.TrimSuffix(max(expiry.Sub(now), time.Minute).Round(time.Minute).String(), "0s")
}

func appSource(app protocol.App) string {
	switch {
	case app.Remote != nil:
		return "remote " + remoteHost(*app.Remote)
	case app.Release != nil && app.Release.Name != "":
		return "registry " + app.Release.Name + "@" + app.Release.Version
	case app.Source:
		return "source"
	}
	repository, digest, _ := strings.Cut(app.Image, "@sha256:")
	return "image " + repository + "@sha256:" + digest[:12]
}

func accessSummary(access *protocol.AppAccess) string {
	parts := []string{accessRule(*access.Server)}
	for _, tool := range slices.Sorted(maps.Keys(access.Tools)) {
		parts = append(parts, tool+": "+accessRule(access.Tools[tool]))
	}
	return strings.Join(parts, ", ")
}

func accessRule(rule protocol.AccessRule) string {
	text := "public"
	if rule.OAuth != nil {
		text = strings.Join(append([]string{"oauth"}, rule.OAuth.Scopes...), " ")
	}
	switch {
	case rule.Callers == nil:
		return text
	case len(rule.Callers) == 0:
		return text + " (callers: none)"
	}
	return text + " (callers: " + strings.Join(rule.Callers, " ") + ")"
}

func remoteHost(remote protocol.Remote) string {
	u, _ := url.Parse(remote.URL)
	return u.Host
}

func egressSummary(app protocol.App) string {
	if app.Remote != nil {
		host := remoteHost(*app.Remote)
		if !strings.Contains(host, ":") {
			host += ":443"
		}
		return host
	}
	switch {
	case app.Egress == nil:
		return "any"
	case len(app.Egress) == 0:
		return "none"
	}
	return egressDestinations(app.Egress)
}

func egressDestinations(egress protocol.Egress) string {
	destinations := make([]string, len(egress))
	for i, destination := range egress {
		ports := make([]string, len(destination.Ports))
		for j, port := range destination.Ports {
			ports[j] = strconv.Itoa(int(port))
		}
		destinations[i] = destination.Host + ":" + strings.Join(ports, ",")
	}
	return strings.Join(destinations, " ")
}

func deniedEgress(session protocol.SessionResponse, app string) string {
	if i := slices.IndexFunc(session.DeniedEgress, func(d protocol.DeniedEgress) bool { return d.App == app }); i >= 0 {
		return egressDestinations(session.DeniedEgress[i].Egress)
	}
	return ""
}

func newRegistriesCommand(config *commandConfig) *cobra.Command {
	return commandGroup("registries", "Choose the MCP registries that list production apps",
		&cobra.Command{
			Use:     "get APP",
			Short:   "Show the MCP registries that list a production app",
			Example: "  # Where an app is listed, under which name and version\n  holon registries get weather",
			Args:    cobra.ExactArgs(1),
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
			Use:     "delete APP",
			Short:   "List a production app where the installation lists its public apps",
			Example: "  # Return an app to the installation's registries if it is public\n  holon registries delete orders",
			Args:    cobra.ExactArgs(1),
			RunE:    func(cmd *cobra.Command, args []string) error { return setRegistries(cmd, config, args[0], nil) },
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
	app := targets[0].app
	app.Registries = registries
	accepted, err := targets[0].replace(cmd.Context(), manager, []protocol.App{app})
	if err != nil {
		return err
	}
	return writeListings(cmd.OutOrStdout(), accepted, name)
}

func writeListings(output io.Writer, session protocol.SessionResponse, app string) error {
	return writeTable(output, "APP\tNAME\tVERSION\tREGISTRY", func(table io.Writer) {
		listing := protocol.Listing{Name: "-", Version: "-", Registries: []string{"-"}}
		if i := slices.IndexFunc(session.Listings, func(listing protocol.Listing) bool { return listing.App == app }); i >= 0 {
			listing = session.Listings[i]
		}
		for _, registry := range listing.Registries {
			_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", app, listing.Name, listing.Version, registry)
		}
	})
}

func newEgressCommand(config *commandConfig) *cobra.Command {
	return commandGroup("egress", "Manage the installation's egress ceiling",
		&cobra.Command{
			Use:     "get APP|'*'",
			Short:   "Show an app's egress ceiling, or the installation-wide one",
			Example: "  # An app's egress ceiling\n  holon egress get chat\n\n  # The installation-wide ceiling\n  holon egress get '*'",
			Args:    cobra.ExactArgs(1),
			RunE:    func(cmd *cobra.Command, args []string) error { return runEgress(cmd, config, args[0], nil) },
		},
		&cobra.Command{
			Use:   "set APP|'*' [HOST:PORT...]",
			Short: "Limit an app's egress to the destinations, or to none",
			Example: `  # Limit an app to the destinations
  holon egress set chat api.example.com:443 db.example.com:5432

  # Allow no egress
  holon egress set chat

  # The installation-wide ceiling
  holon egress set '*' api.example.com:443`,
			Args: cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				allow := protocol.Egress{}
				for _, destination := range args[1:] {
					host, port, err := net.SplitHostPort(destination)
					if err != nil {
						return err
					}
					number, err := strconv.ParseInt(port, 10, 32)
					if err != nil {
						return fmt.Errorf("port in %q must be an integer", destination)
					}
					allow = append(allow, protocol.EgressDestination{Host: host, Ports: []int32{int32(number)}})
				}
				allow, err := allow.Normalize()
				if err != nil {
					return err
				}
				return runEgress(cmd, config, args[0], &protocol.AppEgressPolicy{Allow: allow})
			},
		},
		&cobra.Command{
			Use:     "delete APP|'*'",
			Short:   "Remove an app's egress ceiling",
			Example: "  # Remove an app's ceiling\n  holon egress delete chat\n\n  # Remove the installation-wide ceiling\n  holon egress delete '*'",
			Args:    cobra.ExactArgs(1),
			RunE:    func(cmd *cobra.Command, args []string) error { return runEgress(cmd, config, args[0], &protocol.AppEgressPolicy{}) },
		},
	)
}

func runEgress(cmd *cobra.Command, config *commandConfig, app string, policy *protocol.AppEgressPolicy) error {
	if app != "*" && !protocol.ValidAppName(app) {
		return fmt.Errorf("invalid app name %q", app)
	}
	ctx := cmd.Context()
	client, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	var result protocol.EgressResponse
	err = client.Call(ctx, protocol.AdminHost, protocol.ToolGetEgress, protocol.EgressRequest{App: app}, &result)
	if err == nil && policy != nil {
		input := protocol.SetEgressRequest{
			EgressRequest:     protocol.EgressRequest{App: app},
			WritePrecondition: protocol.WritePrecondition{ExpectedRevision: result.Revision, CreateOnly: result.Revision == ""},
			Policy:            *policy,
		}
		result = protocol.EgressResponse{}
		err = client.Call(ctx, protocol.AdminHost, protocol.ToolSetEgress, input, &result)
	}
	if err != nil {
		return err
	}
	return writeTable(cmd.OutOrStdout(), "APP\tCEILING\tSTATUS", func(table io.Writer) {
		ceiling := "none set"
		if result.Allow != nil && len(result.Allow) == 0 {
			ceiling = "no egress"
		} else if len(result.Allow) != 0 {
			var destinations []string
			for _, destination := range result.Allow {
				for _, port := range destination.Ports {
					destinations = append(destinations, net.JoinHostPort(destination.Host, strconv.Itoa(int(port))))
				}
			}
			ceiling = strings.Join(destinations, " ")
		}
		status := "applying"
		if result.Status.Degraded {
			status = "degraded: " + result.Status.Message
		} else if result.Status.Reconciled && result.Status.RolloutComplete {
			status = "applied"
		}
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", result.App, ceiling, status)
	})
}

func newLogsCommand(config *commandConfig) *cobra.Command {
	var since string
	var follow bool
	cmd := withScope(&cobra.Command{
		Use:   "logs [APP]",
		Short: "Show what apps write to stdout and stderr, and each MCP call",
		Long:  "Show what an app, or every app, writes to stdout and stderr, with Holon's record of each MCP call. Without --env or --session, it reads the development session that runs the app.",
		Example: `  # The development session's logs
  holon logs chat

  # Production, from the last hour on, then as they arrive
  holon logs chat --env prod --since 1h -f

  # Every app in one development session
  holon logs --session my-session`,
		Args: cobra.MaximumNArgs(1)},
		func(cmd *cobra.Command, args []string, scope configurationScope) error {
			manager, err := NewClient(cmd.Context(), config.Auth)
			if err != nil {
				return err
			}
			input := protocol.SessionLogsRequest{SessionRequest: protocol.SessionRequest{Session: string(scope)}, Since: since}
			if len(args) > 0 {
				input.App = args[0]
			}
			if scope == "" {
				sessions, err := scopeSessions(cmd.Context(), manager, "")
				if err != nil {
					return err
				}
				var names []string
				for _, session := range sessions {
					if input.App == "" || slices.ContainsFunc(session.Apps, func(candidate protocol.App) bool { return candidate.Name == input.App }) {
						names = append(names, session.Name)
					}
				}
				switch len(names) {
				case 1:
					input.Session = names[0]
				case 0:
					if input.App == "" {
						return errors.New("no development session is running; use --env prod for production")
					}
					return fmt.Errorf("app %s is not in any development session; use --env prod for production", input.App)
				default:
					return fmt.Errorf("choose a development session with --session: %s", strings.Join(names, ", "))
				}
			}
			if follow {
				return manager.StreamLogs(cmd.Context(), input, cmd.OutOrStdout())
			}
			var logs protocol.SessionLogs
			if err := manager.Call(cmd.Context(), ControlPlane(input.Session), protocol.ToolGetLogs, input, &logs); err != nil {
				return err
			}
			var lines strings.Builder
			for _, r := range logs.Records {
				if at, err := time.Parse(time.RFC3339Nano, r.Time); err == nil {
					r.Time = at.Local().Format(time.TimeOnly)
				}
				lines.WriteString(r.Line())
			}
			_, err = io.WriteString(cmd.OutOrStdout(), lines.String())
			return err
		})
	cmd.Flags().StringVar(&since, "since", "", "Start this duration ago or at this RFC 3339 time (default 15m)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep showing logs as they arrive")
	return cmd
}

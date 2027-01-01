package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

const targetHelp = "TARGET is an MCP server's URL, [ALIAS=]URL to send <ALIAS>_MCP_TOKEN as its bearer token, an MCP registry version URL (its streamable-http remote is used), or the name of an app that the app in the working directory requires."

func newList(signIn typegen.SignIn, resolveApp appResolver) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "list TARGET", Short: "List an MCP server's tools, prompts and resources",
		Long: "List an MCP server's tools, prompts, resources and resource templates, after its name, version, negotiated protocol version and instructions.\n\n" + targetHelp,
		Example: `  # A remote server
  holon list https://huggingface.co/mcp

  # An app that the app here requires
  holon list huggingface

  # A server that requires a token: DOCS_MCP_TOKEN is sent to it as a bearer token
  DOCS_MCP_TOKEN=... holon list docs=https://mcp.example.com/mcp

  # Everything the server reported, schemas included
  holon list huggingface --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			session, err := connect(cmd, args[0], typegen.Options{SignIn: signIn, Workspace: resolveApp.workspace("", false)})
			if err != nil {
				return err
			}
			defer session.Close()
			catalog, err := listCatalog(cmd.Context(), session)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), catalog)
			}
			writeCatalog(cmd.OutOrStdout(), catalog)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print everything the server reported as JSON")
	return cmd
}

func newCall(signIn typegen.SignIn, resolveApp appResolver) *cobra.Command {
	var asJSON bool
	var raw string
	cmd := &cobra.Command{
		Use: "call TARGET TOOL [KEY=VALUE...]", Short: "Call a tool on an MCP server",
		Long: "Call a tool on an MCP server and print its result: the structured content when the tool returns some, otherwise its text. A result the tool marks as an error exits 1. A tool that asks to confirm first asks in the terminal.\n\n" +
			"Each KEY=VALUE is one argument. VALUE is read as JSON (5, true, [1,2], {\"a\":1}), or else as a string, so q=hello sends \"hello\"; quote a string that reads as JSON, as in id='\"123\"'. --args supplies a JSON object of arguments, which KEY=VALUE pairs override.\n\n" + targetHelp,
		Example: `  # Call a remote server's tool
  holon call https://huggingface.co/mcp hub_repo_details repo_ids='["openai/gpt-oss-120b"]'

  # An app that the app here requires
  holon call huggingface hub_repo_details repo_ids='["openai/gpt-oss-120b"]'

  # Arguments as a JSON object
  holon call huggingface hub_repo_details --args '{"repo_ids":["openai/gpt-oss-120b"]}'

  # The complete MCP result
  holon call huggingface hub_repo_details repo_ids='["openai/gpt-oss-120b"]' --json`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			session, err := connect(cmd, args[0], typegen.Options{SignIn: signIn, Workspace: resolveApp.workspace("", false), Elicit: ask(cmd.Context(), cmd.InOrStdin(), cmd.ErrOrStderr())})
			if err != nil {
				return err
			}
			defer session.Close()
			arguments, err := callArguments(args[2:], raw)
			if err != nil {
				return err
			}
			result, err := session.CallTool(cmd.Context(), &mcp.CallToolParams{Name: args[1], Arguments: arguments})
			if _, answered := errors.AsType[*jsonrpc.Error](err); answered {
				var names []string
				for tool, unlisted := range session.Tools(cmd.Context(), nil) {
					if unlisted != nil || tool.Name == args[1] {
						return err
					}
					names = append(names, tool.Name)
				}
				return fmt.Errorf("%w; %s lists %s", err, args[0], cmp.Or(strings.Join(names, ", "), "no tools"))
			}
			if err != nil {
				return err
			}
			if asJSON {
				err = writeJSON(cmd.OutOrStdout(), result)
			} else {
				err = writeResult(cmd.OutOrStdout(), result)
			}
			if err == nil && result.IsError {
				err = fmt.Errorf("%s returned an error", args[1])
			}
			return err
		},
	}
	cmd.Flags().StringVar(&raw, "args", "", "Arguments as a JSON object")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the complete MCP result as JSON")
	return cmd
}

// printable drops the control characters of a server's text, but for its line ends.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return -1
		}
		return r
	}, text)
}

func ask(ctx context.Context, in io.Reader, out io.Writer) typegen.Elicit {
	var asking sync.Mutex
	lines := bufio.NewReader(in)
	return func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asking.Lock()
		defer asking.Unlock()
		form, _ := request.Params.RequestedSchema.(map[string]any)
		fields, _ := form["properties"].(map[string]any)
		supported := request.Params.URL == "" && len(fields) <= 1
		field, prompt := "", request.Params.Message+" [y/N] "
		for name, schema := range fields {
			schema, _ := schema.(map[string]any)
			title, _ := schema["title"].(string)
			field, prompt = name, request.Params.Message+"\n"+cmp.Or(title, name)+": "
			supported = supported && schema["type"] == "string"
		}
		if !supported {
			return nil, fmt.Errorf("holon can answer only yes or one text, and was asked: %s", strings.TrimSpace(request.Params.Message+" "+request.Params.URL))
		}
		if _, err := io.WriteString(out, printable(prompt)); err != nil {
			return nil, err
		}
		answered := make(chan string, 1)
		go func() {
			line, _ := lines.ReadString('\n')
			answered <- strings.TrimRight(line, "\r\n")
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case answer := <-answered:
			switch yes := strings.ToLower(strings.TrimSpace(answer)); {
			case len(fields) == 1 && answer != "":
				return &mcp.ElicitResult{Action: "accept", Content: map[string]any{field: answer}}, nil
			case len(fields) == 0 && (yes == "y" || yes == "yes"):
				return &mcp.ElicitResult{Action: "accept"}, nil
			}
			return &mcp.ElicitResult{Action: "decline"}, nil
		}
	}
}

func connect(cmd *cobra.Command, arg string, options typegen.Options) (*mcp.ClientSession, error) {
	source, err := typegen.ParseSource(arg)
	if _, path := source.Server.(typegen.Path); err == nil && path {
		const hint = "for a server's source, pass the MCP URL it runs at, such as the one holon dev prints"
		app, err := typegen.ServerJSON(".")
		if app == nil && err == nil {
			app, err = typegen.Descriptor(cmd.Context(), cmp.Or(EnclosingProject(".").App.Entry, "."), options)
		}
		if err != nil {
			return nil, fmt.Errorf("%s is not a URL, and what the app here requires is not known; %s: %w", arg, hint, err)
		}
		requirement, ok := app.Requires[arg]
		if !ok {
			return nil, fmt.Errorf("%s is not a URL or an app that the app here requires (%s); %s", arg, cmp.Or(strings.Join(slices.Sorted(maps.Keys(app.Requires)), ", "), "none"), hint)
		}
		if source, err = typegen.RequiredSource(arg, requirement, typegen.Path{}); err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	options.Stderr = cmd.ErrOrStderr()
	return typegen.Connect(cmd.Context(), source, options)
}

type catalog struct {
	*mcp.InitializeResult
	Tools             []*mcp.Tool             `json:"tools"`
	Prompts           []*mcp.Prompt           `json:"prompts"`
	Resources         []*mcp.Resource         `json:"resources"`
	ResourceTemplates []*mcp.ResourceTemplate `json:"resourceTemplates"`
}

func listCatalog(ctx context.Context, session *mcp.ClientSession) (*catalog, error) {
	initialized := session.InitializeResult()
	c := &catalog{InitializeResult: initialized, Tools: []*mcp.Tool{}, Prompts: []*mcp.Prompt{}, Resources: []*mcp.Resource{}, ResourceTemplates: []*mcp.ResourceTemplate{}}
	capabilities := cmp.Or(initialized.Capabilities, &mcp.ServerCapabilities{})
	var group sync.WaitGroup
	var errs [4]error
	if capabilities.Tools != nil {
		group.Go(func() { c.Tools, errs[0] = collect(session.Tools(ctx, nil)) })
	}
	if capabilities.Prompts != nil {
		group.Go(func() { c.Prompts, errs[1] = collect(session.Prompts(ctx, nil)) })
	}
	if capabilities.Resources != nil {
		group.Go(func() { c.Resources, errs[2] = collect(session.Resources(ctx, nil)) })
		group.Go(func() {
			c.ResourceTemplates, errs[3] = collect(session.ResourceTemplates(ctx, nil))
			if len(c.ResourceTemplates) == 0 && errors.Is(errs[3], &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound}) {
				errs[3] = nil
			}
		})
	}
	group.Wait()
	return c, errors.Join(errs[:]...)
}

func collect[T any](items iter.Seq2[T, error]) ([]T, error) {
	all := []T{}
	for item, err := range items {
		if err != nil {
			return all, err
		}
		all = append(all, item)
	}
	return all, nil
}

func writeCatalog(w io.Writer, c *catalog) {
	info := cmp.Or(c.ServerInfo, &mcp.Implementation{})
	fmt.Fprintf(w, "%s %s (protocol %s)\n", cmp.Or(info.Name, "unnamed server"), cmp.Or(info.Version, "unversioned"), c.ProtocolVersion)
	if c.Instructions != "" {
		fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(c.Instructions))
	}
	writeSection(w, "Tools", c.Tools, func(t *mcp.Tool) (string, string) {
		return t.Name + "(" + signature(t.InputSchema) + ")", t.Description
	})
	writeSection(w, "Prompts", c.Prompts, func(p *mcp.Prompt) (string, string) {
		args := make([]string, len(p.Arguments))
		for i, a := range p.Arguments {
			args[i] = a.Name
			if !a.Required {
				args[i] += "?"
			}
		}
		return p.Name + "(" + strings.Join(args, ", ") + ")", p.Description
	})
	writeSection(w, "Resources", c.Resources, func(r *mcp.Resource) (string, string) { return r.URI + "  " + r.Name, r.Description })
	writeSection(w, "Resource templates", c.ResourceTemplates, func(t *mcp.ResourceTemplate) (string, string) { return t.URITemplate + "  " + t.Name, t.Description })
}

func writeSection[T any](w io.Writer, title string, items []T, line func(T) (string, string)) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s (%d)\n", title, len(items))
	for _, item := range items {
		head, description := line(item)
		fmt.Fprintf(w, "  %s\n", head)
		if first, _, _ := strings.Cut(strings.TrimSpace(description), "\n"); first != "" {
			fmt.Fprintf(w, "      %s\n", first)
		}
	}
}

func signature(schema any) string {
	object, _ := schema.(map[string]any)
	properties, _ := object["properties"].(map[string]any)
	required, _ := object["required"].([]any)
	var first, rest []string
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		if slices.Contains(required, any(name)) {
			first = append(first, name)
		} else {
			rest = append(rest, name+"?")
		}
	}
	return strings.Join(append(first, rest...), ", ")
}

func callArguments(pairs []string, raw string) (map[string]json.RawMessage, error) {
	arguments := map[string]json.RawMessage{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &arguments); err != nil || arguments == nil {
			return nil, errors.New("--args must be a JSON object")
		}
	}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("%s: arguments are KEY=VALUE", pair)
		}
		encoded := json.RawMessage(value)
		if json.Unmarshal(encoded, new(any)) != nil {
			encoded, _ = json.Marshal(value)
		}
		arguments[key] = encoded
	}
	return arguments, nil
}

func writeResult(w io.Writer, result *mcp.CallToolResult) error {
	if raw, ok := result.StructuredContent.(json.RawMessage); result.StructuredContent != nil && !(ok && string(raw) == "null") {
		return writeJSON(w, result.StructuredContent)
	}
	for _, content := range result.Content {
		var err error
		if text, ok := content.(*mcp.TextContent); ok {
			_, err = fmt.Fprintln(w, strings.TrimSuffix(text.Text, "\n"))
		} else {
			err = writeJSON(w, content)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

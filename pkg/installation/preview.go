package installation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const (
	cloudOrigin    = "https://holon.tools"
	previewChanged = "The pull request has changed since this event."
)

var notInLabel = regexp.MustCompile(`[^a-z0-9]+`)

type previewEvent struct {
	Repository struct{ Name string }
	Pull       *struct {
		Number, ID int64
		State      string
		Head       struct {
			SHA  string
			Repo struct {
				FullName string `json:"full_name"`
			}
		}
	} `json:"pull_request"`
}

type previewApp struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Seconds int    `json:"seconds,omitzero"`
	Reason  string `json:"reason,omitzero"`
	Output  string `json:"output,omitzero"`
	Path    string `json:"path,omitzero"`
}

type previewReport struct {
	State   string       `json:"state"`
	SHA     string       `json:"sha,omitzero"`
	Kept    bool         `json:"kept,omitzero"`
	Apps    []previewApp `json:"apps,omitzero"`
	Origin  string       `json:"origin,omitzero"`
	Expires string       `json:"expires,omitzero"`
	Error   string       `json:"error,omitzero"`
}

type previewAnswer struct{ Delivery, Body string }

func newPreviewCommand(config *commandConfig) *cobra.Command {
	return withProgress(&cobra.Command{
		Use: "preview [APP...]", Short: "Preview a pull request from its GitHub Actions job",
		Long: "Keep one development session for the pull request of this GitHub Actions job, and delete it once the pull request closes. " +
			"Holon[bot] shows the session in a comment and a deployment. A scheduled job marks the previews that expired. " +
			"The job needs the permission id-token: write.\n\n" +
			"APP is an app in holon.yaml. Without APP arguments, every app is previewed.",
		Example: "  # Preview every app in holon.yaml\n  holon preview\n\n  # Preview an app and the apps it requires\n  holon preview website",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPreview(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *config, args)
		},
	}, config, "Done")
}

func runPreview(ctx context.Context, stdout, stderr io.Writer, config commandConfig, args []string) error {
	var event previewEvent
	data, err := os.ReadFile(os.Getenv("GITHUB_EVENT_PATH"))
	if err == nil {
		err = json.Unmarshal(data, &event)
	}
	if err != nil {
		return fmt.Errorf("holon preview runs in a GitHub Actions job: %w", err)
	}
	pull := event.Pull
	if pull == nil {
		_, err := config.callCloud(ctx, "expire_previews", nil)
		return err
	}
	if pull.Head.Repo.FullName != os.Getenv("GITHUB_REPOSITORY") {
		_, err := fmt.Fprintln(stdout, "Pull requests from forks get no preview.")
		return err
	}
	session := func(suffix string) string {
		suffix = fmt.Sprintf("-pr-%d-%d%s", pull.Number, pull.ID, suffix)
		name := notInLabel.ReplaceAllString(strings.ToLower(event.Repository.Name), "-")
		return strings.Trim(name[:min(len(name), 63-len(suffix))], "-") + suffix
	}
	var answer previewAnswer
	var failures error
	report := func(preview previewReport) string {
		var err error
		answer, err = config.callCloud(ctx, "report_preview", &preview)
		failures = errors.Join(failures, err)
		return answer.Delivery
	}
	name, ttl, closed := session(""), int64(protocol.MaxTTLSeconds), pull.State == "closed"
	if closed {
		delivery := report(previewReport{State: "closed"})
		if delivery == "stale" {
			_, err := fmt.Fprintln(stdout, previewChanged)
			return err
		}
		manager, err := NewClient(ctx, config.Auth)
		if err == nil {
			err = manager.DeleteSession(ctx, name, "", false)
			manager.Close()
		}
		if err != nil || delivery != "kept" {
			return errors.Join(failures, err)
		}
		name, ttl = session("-merged"), int64(24*time.Hour/time.Second)
	}
	building := func(apps []previewApp) string {
		return report(previewReport{State: "building", SHA: pull.Head.SHA, Kept: closed, Apps: apps})
	}
	if building([]previewApp{}) == "stale" {
		_, err := fmt.Fprintln(stdout, previewChanged)
		return err
	}
	running, built := context.WithCancel(ctx)
	defer built()
	var updates sync.WaitGroup
	if answer.Delivery == "posted" {
		updates.Go(func() {
			var shown []previewApp
			for {
				select {
				case <-running.Done():
					return
				case <-time.After(time.Second):
					if apps := config.output.previewApps(); !slices.Equal(apps, shown) {
						building(apps)
						shown = apps
					}
				}
			}
		})
	}
	preview := previewReport{State: "ready"}
	var pages []protocol.SessionEndpoint
	if err = config.selectProject(args); err == nil {
		err = runDev(ctx, config.apps, stdout, stderr, config, devOptions{ttl: &ttl, session: name, ready: func(manager *Client, session protocol.SessionResponse) (err error) {
			preview.Expires = session.ExpiresAt
			if preview.Origin, err = manager.sessionAudience(session.Name); err == nil {
				pages, err = manager.pages(ctx, session)
			}
			return err
		}})
	}
	built()
	updates.Wait()
	if err != nil {
		preview = previewReport{State: "failed", Error: tail(err.Error(), 4000)}
	}
	preview.SHA, preview.Kept, preview.Apps = pull.Head.SHA, closed, config.output.previewApps()
	for _, page := range pages {
		if i := slices.IndexFunc(preview.Apps, func(a previewApp) bool { return a.Name == page.Name }); i >= 0 {
			preview.Apps[i].Path = strings.TrimPrefix(page.URL, preview.Origin)
		}
	}
	if report(preview) == "not_installed" {
		failures = errors.Join(failures, summarize(answer.Body))
		_, _ = fmt.Fprintln(stdout, "Install Holon[bot] to show the preview on the pull request: https://github.com/apps/holon-bot/installations/new")
	}
	return errors.Join(err, failures)
}

func (config commandConfig) callCloud(ctx context.Context, tool string, preview *previewReport) (answer previewAnswer, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("Holon Cloud: %w", err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL") == "" {
		return answer, errors.New("grant the job id-token: write to show the preview")
	}
	token, err := (&Client{httpClient: cmp.Or(config.Auth.HTTPClient, http.DefaultClient)}).githubToken(ctx, cloudOrigin)
	if err != nil {
		return answer, err
	}
	arguments := map[string]any{"token": token}
	if preview != nil {
		arguments["preview"] = preview
	}
	session, err := typegen.Connect(ctx, typegen.Source{Alias: "cloud", Server: typegen.Endpoint(cloudOrigin + protocol.MCPPath + "/cloud")}, typegen.Options{HTTPClient: config.Auth.HTTPClient})
	if err != nil {
		return answer, err
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: arguments})
	if err != nil {
		return answer, err
	}
	if result.IsError {
		var text strings.Builder
		for _, part := range result.Content {
			if part, ok := part.(*mcp.TextContent); ok {
				text.WriteString(part.Text)
			}
		}
		return answer, errors.New(cmp.Or(text.String(), tool+" failed"))
	}
	data, err := json.Marshal(result.StructuredContent)
	if err == nil {
		err = json.Unmarshal(data, &answer)
	}
	return answer, err
}

func (o *progressOutput) previewApps() []previewApp {
	o.mu.Lock()
	defer o.mu.Unlock()
	apps := []previewApp{}
	for _, name := range slices.Sorted(maps.Keys(o.rows)) {
		if !protocol.ValidAppName(name) {
			continue
		}
		app, row := previewApp{Name: name, State: "building"}, o.rows[name]
		switch row.state {
		case ansi.ProgramStateDone:
			app.State, app.Seconds = "ready", int(math.Round(row.took.Seconds()))
		case ansi.ProgramStateError:
			app.State, app.Reason, app.Output = "failed", strings.ToValidUTF8(row.reason[:min(len(row.reason), 500)], ""), tail(row.output, 2000)
		}
		apps = append(apps, app)
	}
	return apps
}

func tail(text string, limit int) string {
	return strings.ToValidUTF8(text[max(0, len(text)-limit):], "")
}

func summarize(body string) error {
	file, err := os.OpenFile(os.Getenv("GITHUB_STEP_SUMMARY"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, body)
	return errors.Join(err, file.Close())
}

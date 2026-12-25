package installation

import (
	"fmt"
	"strings"
	"time"

	"github.com/holon-sh/protocol"
)

type (
	// sessionAnswer is a session's answer with what the installation worked out about its apps when it was read, which
	// protocol.SessionResponse does not carry yet. An older installation sends no compute.
	sessionAnswer struct {
		protocol.SessionResponse

		Compute sessionCompute `json:"compute"`
	}
	sessionCompute struct {
		Apps []appCompute `json:"apps"`
	}
	appCompute struct {
		App     string   `json:"app"`
		Session string   `json:"session"`
		Notices []notice `json:"notices"`
	}
	// notice is one thing that happened to an app, in the installation's own sentence.
	notice struct {
		Reason  string `json:"reason"`
		Phase   string `json:"phase"`
		LastAt  string `json:"lastAt"`
		Message string `json:"message"`
	}
)

// lines are the notices of app, or of every app when app is empty.
func (c sessionCompute) lines(app string) []string {
	var lines []string
	for _, a := range c.Apps {
		for _, n := range a.Notices {
			if app == "" || app == a.App {
				lines = append(lines, a.line(n))
			}
		}
	}
	return lines
}

// line is the notice as the installation wrote it. After the app's exit that nothing explains, it adds the command that
// shows the app's log from before it.
func (a appCompute) line(n notice) string {
	if n.Reason != "exit" || n.Phase == "hook" {
		return n.Message
	}
	scope := "--session " + a.Session
	if a.Session == protocol.ProductionName {
		scope = "--env prod"
	}
	since := 10 * time.Minute
	if at, err := time.Parse(time.RFC3339, n.LastAt); err == nil {
		since = max(since, (time.Since(at) + 5*time.Minute).Round(time.Minute))
	}
	return fmt.Sprintf("%s Its log may say why: holon logs %s %s --since %s", n.Message, a.App, scope, strings.TrimSuffix(since.String(), "0s"))
}

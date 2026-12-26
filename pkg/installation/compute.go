package installation

import (
	"strings"
	"unicode"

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
		Notices []notice `json:"notices"`
	}
	// notice is one thing that happened to an app, in the installation's own sentence. Output is what the app last wrote
	// before an exit that nothing explains.
	notice struct {
		Reason  string `json:"reason"`
		Phase   string `json:"phase"`
		LastAt  string `json:"lastAt"`
		Message string `json:"message"`
		Output  string `json:"output"`
	}
)

// lines are the notices of app, or of every app when app is empty, each with its output under it.
func (c sessionCompute) lines(app string) []string {
	var lines []string
	for _, a := range c.Apps {
		for _, n := range a.Notices {
			if app == "" || app == a.App {
				lines = append(lines, n.text())
			}
		}
	}
	return lines
}

// text is the notice as the installation wrote it, with its output indented under it. The output began as an app's
// log, so no control character but its line breaks and tabs reaches a terminal, or the reader of a preview's progress,
// which takes a carriage return for the end of a line.
func (n notice) text() string {
	output := strings.TrimRight(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, n.Output), "\n")
	if output == "" {
		return n.Message
	}
	return n.Message + "\n  " + strings.ReplaceAll(output, "\n", "\n  ")
}

package installation

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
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
		App string `json:"app"`
		// Effective is what a new instance of the app is given, and Peak the most memory the app itself used in
		// development in the last week with the limit it ran under there. A limit of zero is none.
		Effective compute  `json:"effective"`
		Peak      peak     `json:"peak"`
		Notices   []notice `json:"notices"`
	}
	compute struct {
		MemoryMiB int64 `json:"memoryMiB"`
	}
	peak struct {
		MemoryMiB int64 `json:"memoryMiB"`
		LimitMiB  int64 `json:"limitMiB"`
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

// writePeaks says which of apps used more memory in development than production gives them. It names no size to set,
// because an app that collects garbage uses more of a larger limit.
func writePeaks(out io.Writer, answer sessionCompute, apps []protocol.App) {
	for _, app := range answer.Apps {
		if app.Effective.MemoryMiB == 0 || app.Peak.MemoryMiB <= app.Effective.MemoryMiB ||
			!slices.ContainsFunc(apps, func(deployed protocol.App) bool { return deployed.Name == app.App }) {
			continue
		}
		under := ""
		if app.Peak.LimitMiB != 0 {
			under = ", under a " + memorySize(app.Peak.LimitMiB) + " limit,"
		}
		_, _ = fmt.Fprintf(out, "%s used %s in development%s and has %s in production.\n",
			app.App, memorySize(app.Peak.MemoryMiB), under, memorySize(app.Effective.MemoryMiB))
	}
}

func memorySize(mib int64) string {
	if mib < 1024 {
		return strconv.FormatInt(mib, 10) + " MiB"
	}
	return strconv.FormatFloat(math.Round(float64(mib)/1024*10)/10, 'f', -1, 64) + " GiB"
}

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

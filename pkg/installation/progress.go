package installation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/opencontainers/go-digest"
	"golang.org/x/term"
	"k8s.io/utils/clock"
)

const progressItemsID = "holon/items"

type progressTick struct{}

type progressRow struct {
	tea.ProgramStatus
	started time.Time
}

type progressOutput struct {
	mu               sync.Mutex
	program          *tea.Program
	spinner          spinner.Model
	stderr           io.Writer
	verbose          bool
	clock            clock.PassiveClock
	done             chan error
	rows             map[string]progressRow
	found            map[string]string
	preview, printed string
}

func newProgressOutput(stdout, stderr io.Writer, verbose bool, clk clock.PassiveClock) (*progressOutput, io.Writer, io.Writer) {
	o := &progressOutput{
		stderr: stderr, verbose: verbose, clock: clk,
		rows: map[string]progressRow{}, found: map[string]string{},
	}
	_, outTTY := terminalFile(stdout)
	_, errTTY := terminalFile(stderr)
	if !outTTY || !errTTY {
		return o, stdout, o
	}
	o.spinner = spinner.New(spinner.WithSpinner(spinner.MiniDot))
	o.program, o.done = tea.NewProgram(o, tea.WithOutput(stderr), tea.WithInput(nil), tea.WithoutSignalHandler()), make(chan error, 1)
	go func() { _, err := o.program.Run(); o.done <- err }()
	o.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID("holon")})
	return o, o, o
}

func terminalFile(stream any) (*os.File, bool) {
	file, ok := stream.(*os.File)
	return file, ok && term.IsTerminal(int(file.Fd()))
}

func (o *progressOutput) Write(data []byte) (int, error) {
	if o.program != nil {
		o.program.Send(tea.Printf("%s", strings.TrimSuffix(string(data), "\n"))())
		return len(data), nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stderr.Write(data)
}

func (o *progressOutput) headline(msg string, state tea.ProgramState) { o.status("", msg, state) }

func (o *progressOutput) finishApps(ok bool) {
	o.mu.Lock()
	var working []string
	for name, r := range o.rows {
		if name != "" && r.State == tea.ProgramStateWorking {
			working = append(working, name)
		}
	}
	o.mu.Unlock()
	slices.Sort(working)
	for _, app := range working {
		if ok {
			o.ifNotError(app, func(r progressRow) string { return fmt.Sprintf("ready in %.1f s", o.clock.Since(r.started).Seconds()) }, tea.ProgramStateDone)
		} else {
			o.failed(app, "", "")
		}
	}
}

func (o *progressOutput) ifNotError(app string, msg func(progressRow) string, state tea.ProgramState) {
	o.mu.Lock()
	row := o.rows[app]
	if row.State == tea.ProgramStateError {
		o.mu.Unlock()
		return
	}
	text := msg(row)
	o.mu.Unlock()
	o.status(app, text, state)
}

func (o *progressOutput) unrecorded(app string, cause error) {
	o.ifNotError(app, func(progressRow) string { return fmt.Sprintf("serves this save, but a restart loses it: %v", cause) }, tea.ProgramStateError)
}

func (o *progressOutput) failed(app, reason, output string) {
	lines := slices.DeleteFunc(strings.Split(output, "\n"), func(line string) bool { return strings.TrimSpace(line) == "" })
	if !o.verbose {
		lines = lines[max(0, len(lines)-10):]
	}
	msg := strings.TrimSuffix("failed: "+reason, ": ")
	detail := ""
	if len(lines) > 0 {
		detail = strings.TrimSpace(app+" "+msg) + "\n  " + strings.Join(lines, "\n  ") + "\n"
	}
	o.set(app, msg, tea.ProgramStateError, detail)
}

func (o *progressOutput) status(name, message string, state tea.ProgramState) {
	o.set(name, message, state, "")
}

func (o *progressOutput) set(name, message string, state tea.ProgramState, detail string) {
	o.mu.Lock()
	prev, shown := o.rows[name]
	if detail == "" && shown && prev.Message == message && prev.State == state {
		o.mu.Unlock()
		return
	}
	started := prev.started
	if state == tea.ProgramStateWorking && prev.State != tea.ProgramStateWorking {
		started = o.clock.Now()
	}
	status := tea.ProgramStatus{App: "holon", ID: progressStatusID(name), Title: name, Message: message, State: state}
	o.rows[name] = progressRow{status, started}
	o.mu.Unlock()
	if detail != "" {
		o.emit(ansi.SetProgramStatus(status), "", "")
		_, _ = io.WriteString(o, detail)
		return
	}
	o.emit(ansi.SetProgramStatus(status), name, message)
}

func (o *progressOutput) problem(name string, err error) {
	if o == nil {
		return
	}
	if err != nil {
		o.status(name, err.Error(), tea.ProgramStateError)
		return
	}
	o.mu.Lock()
	_, shown := o.rows[name]
	delete(o.rows, name)
	o.mu.Unlock()
	if shown {
		o.emit(ansi.ClearProgramStatusID(progressStatusID(name)), name, "ok")
	}
}

func (o *progressOutput) findings(app string, findings []typegen.Finding) {
	if o == nil {
		return
	}
	var text strings.Builder
	for _, f := range findings {
		fmt.Fprintf(&text, "%s: %s\n", app, f.Message)
	}
	o.mu.Lock()
	changed := o.found[app] != text.String()
	o.found[app] = text.String()
	o.mu.Unlock()
	if changed {
		_, _ = io.WriteString(o, text.String())
	}
}

func (o *progressOutput) emit(osc, name, message string) {
	if o.program != nil {
		o.program.Send(progressTick{})
		o.program.Send(tea.RawMsg{Msg: osc})
	} else if message != "" {
		_, _ = fmt.Fprintln(o, strings.TrimSpace(name+" "+message))
	}
}

func progressStatusID(title string) string {
	if title == "" {
		return "holon"
	}
	return progressItemsID + "/" + digest.FromString(title).Encoded()[:16]
}

func (o *progressOutput) endpoints(stdout io.Writer, heading, block string, provisional bool) error {
	if block == "" {
		return nil
	}
	text := "\n" + heading + "\n" + block
	if o.program != nil {
		if !provisional {
			_, _ = o.Write([]byte(text))
			text = ""
		}
		o.mu.Lock()
		o.preview = text
		o.mu.Unlock()
		o.program.Send(progressTick{})
		return nil
	}
	o.mu.Lock()
	if block == o.printed {
		text = heading + "\n"
	}
	o.printed = block
	o.mu.Unlock()
	_, err := io.WriteString(stdout, text)
	return err
}

func (o *progressOutput) finish(err error, message string) error {
	if o.program == nil {
		return nil
	}
	state := tea.ProgramStateDone
	if errors.Is(err, context.Canceled) {
		state, message = tea.ProgramStateIdle, "Canceled"
	} else if err != nil {
		state, message = tea.ProgramStateError, err.Error()
	}
	status := tea.ProgramStatus{App: "holon", ID: "holon", Message: message, State: state}
	o.mu.Lock()
	preview := o.preview
	o.preview, o.rows[""] = "", progressRow{ProgramStatus: status}
	for name, row := range o.rows {
		if name != "" && row.State == tea.ProgramStateWorking {
			row.State, row.Message = tea.ProgramStateIdle, "not updated"
			o.rows[name] = row
		}
	}
	o.mu.Unlock()
	if preview != "" {
		_, _ = o.Write([]byte(preview))
	}
	o.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressItemsID)})
	o.emit(ansi.SetProgramStatus(status), "", "")
	o.program.Quit()
	return <-o.done
}

func (o *progressOutput) logs() io.Writer {
	if o == nil || !o.verbose {
		return io.Discard
	}
	return o
}

func (o *progressOutput) measure(name, phase string) func() {
	if o == nil || !o.verbose {
		return func() {}
	}
	started := o.clock.Now()
	return func() { _, _ = fmt.Fprintf(o, "Timing %s %s: %s\n", name, phase, o.clock.Since(started).Round(time.Millisecond)) }
}

func (o *progressOutput) Init() tea.Cmd { return nil }

func (o *progressOutput) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	if _, ok := msg.(progressTick); ok {
		cmd = o.spinner.Tick
	} else {
		o.spinner, cmd = o.spinner.Update(msg)
	}
	o.mu.Lock()
	working := false
	for _, r := range o.rows {
		if r.State == tea.ProgramStateWorking {
			working = true
			break
		}
	}
	o.mu.Unlock()
	if !working {
		cmd = nil
	}
	return o, cmd
}

func (o *progressOutput) View() tea.View {
	o.mu.Lock()
	defer o.mu.Unlock()
	glyph := map[tea.ProgramState]string{tea.ProgramStateWorking: o.spinner.View(), tea.ProgramStateDone: "✓", tea.ProgramStateError: "✗"}
	var b strings.Builder
	b.WriteString(o.preview)
	for _, name := range slices.Sorted(maps.Keys(o.rows)) {
		if name != "" {
			item := o.rows[name]
			fmt.Fprintf(&b, "  %s %s  %s\n", cmp.Or(glyph[item.State], " "), item.Title, item.Message)
		}
	}
	if head := o.rows[""]; head.Message != "" {
		fmt.Fprintf(&b, "%s %s", cmp.Or(glyph[head.State], " "), head.Message)
	}
	return tea.NewView(b.String())
}

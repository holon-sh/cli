package installation

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
	"k8s.io/utils/clock"
)

type progressState = tea.ProgramState

const (
	progressIdle    = tea.ProgramStateIdle
	progressWorking = tea.ProgramStateWorking
	progressDone    = tea.ProgramStateDone
	progressError   = tea.ProgramStateError
)

const progressItemsID = "holon/items"

type progressOutput struct {
	mu       sync.Mutex
	program  *tea.Program
	writer   io.Writer
	verbose  bool
	clock    clock.PassiveClock
	renderer errgroup.Group
	statuses map[string]tea.ProgramStatus
	started  map[string]time.Time
	preview  string
	printed  string
}

func newProgressOutput(stdout, stderr io.Writer, verbose bool, clock clock.PassiveClock) (*progressOutput, io.Writer, io.Writer) {
	output := &progressOutput{
		writer: &buildLog{writer: stderr}, verbose: verbose, clock: clock,
		statuses: map[string]tea.ProgramStatus{"": {}}, started: map[string]time.Time{},
	}
	_, outTerminal := terminalFile(stdout)
	_, errTerminal := terminalFile(stderr)
	if !outTerminal || !errTerminal {
		return output, stdout, output.writer
	}
	output.program = tea.NewProgram(newProgressModel(), tea.WithOutput(stderr), tea.WithInput(nil), tea.WithoutSignalHandler())
	output.writer = output
	output.renderer.Go(func() error {
		_, err := output.program.Run()
		return err
	})
	output.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressStatusID(""))})
	return output, output, output
}

func terminalFile(stream any) (*os.File, bool) {
	file, ok := stream.(*os.File)
	return file, ok && term.IsTerminal(int(file.Fd()))
}

func (o *progressOutput) Write(data []byte) (int, error) {
	o.program.Send(tea.Printf("%s", strings.TrimSuffix(string(data), "\n"))())
	return len(data), nil
}

func (o *progressOutput) headline(message string, state progressState) {
	o.status("", message, state)
}

func (o *progressOutput) working(app string) {
	o.status(app, "", progressWorking)
}

func (o *progressOutput) ready(app string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.statuses[app].State != progressError {
		o.show(app, fmt.Sprintf("ready in %.1f s", o.clock.Since(o.started[app]).Seconds()), progressDone)
	}
}

func (o *progressOutput) failed(app, reason string) {
	o.status(app, strings.TrimSuffix("failed: "+reason, ": "), progressError)
}

func (o *progressOutput) removed(app string) {
	o.status(app, "removed", progressDone)
}

func (o *progressOutput) unrecorded(app string, cause error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.statuses[app].State != progressError {
		o.show(app, fmt.Sprintf("serves this save, but a restart loses it: %v", cause), progressError)
	}
}

func (o *progressOutput) status(name, message string, state progressState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.show(name, message, state)
}

func (o *progressOutput) show(name, message string, state progressState) {
	status := tea.ProgramStatus{App: "holon", ID: progressStatusID(name), Title: name, Message: message, State: state}
	previous, shown := o.statuses[name]
	if shown && previous == status {
		return
	}
	if state == progressWorking && (!shown || previous.State != progressWorking) {
		o.started[name] = o.clock.Now()
	}
	o.statuses[name] = status
	o.publish(status, ansi.SetProgramStatus(status), name, message)
}

// problem shows err on the named row, or removes the row when err is nil. A task that never failed stays silent;
// plain output, which cannot remove a line it already printed, reports the recovery instead.
func (o *progressOutput) problem(name string, err error) {
	if o == nil {
		return
	}
	if err != nil {
		o.status(name, err.Error(), progressError)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, shown := o.statuses[name]; !shown {
		return
	}
	delete(o.statuses, name)
	o.publish(progressRemove(name), ansi.ClearProgramStatusID(progressStatusID(name)), name, "ok")
}

// publish sends a row change and an OSC report on a terminal, or prints one line of plain output.
func (o *progressOutput) publish(change tea.Msg, report, name, message string) {
	if o.program == nil {
		if message != "" {
			_, _ = fmt.Fprintln(o.writer, strings.TrimSpace(name+" "+message))
		}
		return
	}
	o.program.Send(change)
	o.program.Send(tea.RawMsg{Msg: report})
}

func progressStatusID(title string) string {
	if title == "" {
		return "holon"
	}
	return progressItemsID + "/" + digest.FromBytes([]byte(title)).Encoded()[:16]
}

type progressPreview string
type progressRemove string
type progressFinished tea.ProgramStatus

func (o *progressOutput) endpoints(
	stdout io.Writer, heading string, manager *Client, name string, apps []manifestApp, provisional bool,
) error {
	block, err := manager.summary(name, apps)
	if err != nil || block == "" {
		return err
	}
	text := "\n" + heading + "\n" + block
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.program != nil {
		if !provisional {
			_, _ = o.Write([]byte(text))
			text = ""
		}
		o.preview = text
		o.program.Send(progressPreview(text))
		return nil
	}
	if block == o.printed {
		text = heading + "\n"
	}
	o.printed = block
	_, err = io.WriteString(stdout, text)
	return err
}

func (o *progressOutput) finish(err error, message string) error {
	if o.program != nil {
		o.mu.Lock()
		if o.preview != "" {
			_, _ = o.Write([]byte(o.preview))
			o.program.Send(progressPreview(""))
		}
		state := progressDone
		if err != nil {
			state, message = progressError, err.Error()
			if errors.Is(err, context.Canceled) {
				state, message = progressIdle, "Canceled"
			}
		}
		status := tea.ProgramStatus{App: "holon", ID: progressStatusID(""), Message: message, State: state}
		o.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressItemsID)})
		o.publish(progressFinished(status), ansi.SetProgramStatus(status), "", message)
		o.program.Send(tea.Quit())
		o.mu.Unlock()
	}
	return o.renderer.Wait()
}

func (o *progressOutput) logs() io.Writer {
	if o == nil || !o.verbose {
		return io.Discard
	}
	return o.writer
}

func (o *progressOutput) measure(name, phase string) func() {
	if o == nil || !o.verbose {
		return func() {}
	}
	started := o.clock.Now()
	return func() {
		_, _ = fmt.Fprintf(o.writer, "Timing %s %s: %s\n", name, phase, o.clock.Since(started).Round(time.Millisecond))
	}
}

type progressModel struct {
	preview string
	rows    []tea.ProgramStatus // Title order, including the headline with an empty title.
	spinner spinner.Model
}

func newProgressModel() *progressModel {
	return &progressModel{
		rows:    []tea.ProgramStatus{{}},
		spinner: spinner.New(spinner.WithSpinner(spinner.MiniDot)),
	}
}

func (m *progressModel) Init() tea.Cmd { return nil }

func (m *progressModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch change := message.(type) {
	case progressPreview:
		m.preview = string(change)
		return m, nil
	case tea.ProgramStatus:
		m.setRow(change)
	case progressRemove:
		if index, found := m.findRow(string(change)); found {
			m.rows = slices.Delete(m.rows, index, index+1)
		}
	case progressFinished:
		m.setRow(tea.ProgramStatus(change))
		for i := 1; i < len(m.rows); i++ {
			row := &m.rows[i]
			if row.State == progressWorking {
				row.State, row.Message = progressIdle, "not updated"
			}
		}
	default:
		var command tea.Cmd
		m.spinner, command = m.spinner.Update(message)
		if command != nil && !m.working() {
			command = nil
		}
		return m, command
	}
	return m, m.spinner.Tick
}

func (m *progressModel) findRow(title string) (int, bool) {
	return slices.BinarySearchFunc(m.rows, title, func(row tea.ProgramStatus, title string) int {
		return strings.Compare(row.Title, title)
	})
}

func (m *progressModel) setRow(status tea.ProgramStatus) {
	index, found := m.findRow(status.Title)
	if found {
		m.rows[index] = status
	} else {
		m.rows = slices.Insert(m.rows, index, status)
	}
}

func (m *progressModel) working() bool {
	return slices.ContainsFunc(m.rows, func(s tea.ProgramStatus) bool { return s.State == progressWorking })
}

func (m *progressModel) indicator(state progressState) string {
	switch state {
	case progressWorking:
		return m.spinner.View()
	case progressDone:
		return "✓"
	case progressError:
		return "✗"
	default:
		return " "
	}
}

func (m *progressModel) View() tea.View {
	if len(m.rows) == 0 {
		return tea.NewView(m.preview)
	}
	var content strings.Builder
	content.WriteString(m.preview)
	for _, item := range m.rows[1:] {
		_, _ = fmt.Fprintf(&content, "  %s %s  %s\n", m.indicator(item.State), item.Title, item.Message)
	}
	headline := m.rows[0]
	if headline.Message != "" {
		_, _ = fmt.Fprintf(&content, "%s %s", m.indicator(headline.State), headline.Message)
	}
	return tea.NewView(content.String())
}

type buildLog struct {
	mu     sync.Mutex
	writer io.Writer
}

func (l *buildLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.writer.Write(data)
}

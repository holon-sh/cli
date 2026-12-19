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
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
	"k8s.io/utils/clock"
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
	found    map[string]string
	preview  string
	printed  string
}

func newProgressOutput(stdout, stderr io.Writer, verbose bool, clock clock.PassiveClock) (*progressOutput, io.Writer, io.Writer) {
	output := &progressOutput{
		writer: &buildLog{writer: stderr}, verbose: verbose, clock: clock,
		statuses: map[string]tea.ProgramStatus{}, started: map[string]time.Time{}, found: map[string]string{},
	}
	_, outTerminal := terminalFile(stdout)
	_, errTerminal := terminalFile(stderr)
	if !outTerminal || !errTerminal {
		return output, stdout, output.writer
	}
	output.start(tea.NewProgram(newProgressModel(), tea.WithOutput(stderr), tea.WithInput(nil), tea.WithoutSignalHandler()))
	output.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressStatusID(""))})
	return output, output, output
}

func (o *progressOutput) start(program *tea.Program) {
	o.program, o.writer = program, o
	o.renderer.Go(func() error {
		_, err := program.Run()
		return err
	})
}

func terminalFile(stream any) (*os.File, bool) {
	file, ok := stream.(*os.File)
	return file, ok && term.IsTerminal(int(file.Fd()))
}

func (o *progressOutput) Write(data []byte) (int, error) {
	o.program.Send(tea.Printf("%s", strings.TrimSuffix(string(data), "\n"))())
	return len(data), nil
}

func (o *progressOutput) headline(message string, state tea.ProgramState) {
	o.status("", message, state)
}

func (o *progressOutput) working(app string) {
	o.status(app, "", tea.ProgramStateWorking)
}

func (o *progressOutput) ready(app string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.statuses[app].State != tea.ProgramStateError {
		o.show(app, fmt.Sprintf("ready in %.1f s", o.clock.Since(o.started[app]).Seconds()), tea.ProgramStateDone)
	}
}

func (o *progressOutput) failed(app, reason, output string) {
	lines := slices.DeleteFunc(strings.Split(output, "\n"), func(line string) bool { return strings.TrimSpace(line) == "" })
	if !o.verbose {
		lines = lines[max(0, len(lines)-10):]
	}
	message := strings.TrimSuffix("failed: "+reason, ": ")
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(lines) == 0 {
		o.show(app, message, tea.ProgramStateError)
		return
	}
	status := newProgressStatus(app, message, tea.ProgramStateError)
	o.statuses[app] = status
	if o.program != nil {
		o.publish(status, ansi.SetProgramStatus(status), app, message)
	}
	_, _ = fmt.Fprintln(o.writer, strings.TrimSpace(app+" "+message)+"\n  "+strings.Join(lines, "\n  "))
}

func (o *progressOutput) unrecorded(app string, cause error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.statuses[app].State != tea.ProgramStateError {
		o.show(app, fmt.Sprintf("serves this save, but a restart loses it: %v", cause), tea.ProgramStateError)
	}
}

func (o *progressOutput) status(name, message string, state tea.ProgramState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.show(name, message, state)
}

func (o *progressOutput) show(name, message string, state tea.ProgramState) {
	previous, shown := o.statuses[name]
	if shown && previous.Message == message && previous.State == state {
		return
	}
	if state == tea.ProgramStateWorking && previous.State != tea.ProgramStateWorking {
		o.started[name] = o.clock.Now()
	}
	status := newProgressStatus(name, message, state)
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
		o.status(name, err.Error(), tea.ProgramStateError)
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

func (o *progressOutput) findings(app string, findings []typegen.Finding) {
	if o == nil {
		return
	}
	var text strings.Builder
	for _, finding := range findings {
		fmt.Fprintf(&text, "%s: %s\n", app, finding.Message)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.found[app] != text.String() {
		o.found[app] = text.String()
		_, _ = io.WriteString(o.writer, text.String())
	}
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

func newProgressStatus(title, message string, state tea.ProgramState) tea.ProgramStatus {
	return tea.ProgramStatus{App: "holon", ID: progressStatusID(title), Title: title, Message: message, State: state}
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
		state := tea.ProgramStateDone
		if err != nil {
			state, message = tea.ProgramStateError, err.Error()
			if errors.Is(err, context.Canceled) {
				state, message = tea.ProgramStateIdle, "Canceled"
			}
		}
		status := newProgressStatus("", message, state)
		o.mu.Lock()
		if o.preview != "" {
			_, _ = o.Write([]byte(o.preview))
			o.program.Send(progressPreview(""))
		}
		o.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressItemsID)})
		o.publish(progressFinished(status), ansi.SetProgramStatus(status), "", message)
		o.program.Quit()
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
	items   []tea.ProgramStatus
	status  tea.ProgramStatus
	spinner spinner.Model
}

func newProgressModel() *progressModel {
	return &progressModel{spinner: spinner.New(spinner.WithSpinner(spinner.MiniDot))}
}

func (m *progressModel) Init() tea.Cmd { return nil }

func (m *progressModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch change := message.(type) {
	case progressPreview:
		m.preview = string(change)
		return m, nil
	case tea.ProgramStatus:
		if change.Title == "" {
			m.status = change
		} else if index, found := m.findRow(change.Title); found {
			m.items[index] = change
		} else {
			m.items = slices.Insert(m.items, index, change)
		}
	case progressRemove:
		if index, found := m.findRow(string(change)); found {
			m.items = slices.Delete(m.items, index, index+1)
		}
	case progressFinished:
		m.status = tea.ProgramStatus(change)
		for i := range m.items {
			row := &m.items[i]
			if row.State == tea.ProgramStateWorking {
				row.State, row.Message = tea.ProgramStateIdle, "not updated"
			}
		}
		return m, nil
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
	return slices.BinarySearchFunc(m.items, title, func(row tea.ProgramStatus, title string) int {
		return strings.Compare(row.Title, title)
	})
}

func (m *progressModel) working() bool {
	return m.status.State == tea.ProgramStateWorking || slices.ContainsFunc(m.items, func(s tea.ProgramStatus) bool { return s.State == tea.ProgramStateWorking })
}

func (m *progressModel) indicator(state tea.ProgramState) string {
	switch state {
	case tea.ProgramStateWorking:
		return m.spinner.View()
	case tea.ProgramStateDone:
		return "✓"
	case tea.ProgramStateError:
		return "✗"
	default:
		return " "
	}
}

func (m *progressModel) View() tea.View {
	var content strings.Builder
	content.WriteString(m.preview)
	for _, item := range m.items {
		_, _ = fmt.Fprintf(&content, "  %s %s  %s\n", m.indicator(item.State), item.Title, item.Message)
	}
	if m.status.Message != "" {
		_, _ = fmt.Fprintf(&content, "%s %s", m.indicator(m.status.State), m.status.Message)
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

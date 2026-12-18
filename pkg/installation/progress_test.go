package installation

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/holon-sh/cli/pkg/typegen"
	"k8s.io/utils/clock"
)

func TestProgressTransitions(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		state         tea.ProgramState
		err           error
	}{
		{name: "terminal canceled", err: context.Canceled, state: "idle", message: "Canceled"},
		{name: "terminal succeeded", state: "done", message: "Finished"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream bytes.Buffer
			output, _, _ := newProgressOutput(io.Discard, &stream, false, clock.RealClock{})
			output.program = tea.NewProgram(newProgressModel(), tea.WithOutput(&stream), tea.WithInput(nil),
				tea.WithoutSignalHandler(), tea.WithEnvironment([]string{"TERM=xterm-256color"}), tea.WithWindowSize(120, 40))
			output.renderer.Go(func() error {
				_, err := output.program.Run()
				return err
			})
			for range 2 {
				output.working("alpha")
				output.problem("editor imports", errors.New("write failed"))
				output.headline("Watching for changes", tea.ProgramStateIdle)
			}
			output.problem("editor imports", nil)
			output.problem("never reported", nil)
			output.problem("remote deployment", errors.New("update failed"))
			if err := output.finish(tc.err, "Finished"); err != nil {
				t.Fatal(err)
			}
			visible := strings.Join(strings.Fields(ansi.Strip(stream.String())), " ")
			for _, want := range []string{"alpha not updated", "remote deployment update failed", tc.message} {
				if !strings.Contains(visible, want) {
					t.Fatalf("final terminal status = %q, missing %q", visible, want)
				}
			}

			reports := strings.Join(regexp.MustCompile("\x1b]7501;[^\x07]*\x07").FindAllString(stream.String(), -1), "")
			var want strings.Builder
			for _, report := range []string{
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon/items/8ed3f6ad685b959e", Title: "alpha", State: tea.ProgramStateWorking}),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon/items/9bc75227413e7819", Title: "editor imports", Message: "write failed", State: tea.ProgramStateError}),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon", Message: "Watching for changes", State: tea.ProgramStateIdle}),
				ansi.ClearProgramStatusID("holon/items/9bc75227413e7819"),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon/items/19f0c1dff4fa16b3", Title: "remote deployment", Message: "update failed", State: tea.ProgramStateError}),
			} {
				want.WriteString(report)
			}
			want.WriteString(ansi.ClearProgramStatusID("holon/items"))
			want.WriteString(ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon", Message: tc.message, State: tc.state}))
			if reports != want.String() {
				t.Fatalf("OSC reports = %q, want %q", reports, want.String())
			}
		})
	}
}

func TestAnUploadThatFailsBeforeReadinessStaysReported(t *testing.T) {
	var stream bytes.Buffer
	output, _, _ := newProgressOutput(io.Discard, &stream, false, clock.RealClock{})
	output.working("alpha")
	output.unrecorded("alpha", errors.New("refused"))
	output.ready("alpha")
	if shown := stream.String(); !strings.Contains(shown, "a restart loses it: refused") || strings.Contains(shown, "ready") {
		t.Fatalf("status lines = %q", shown)
	}
}

func TestFindingsPrintWhenTheyChange(t *testing.T) {
	var stream bytes.Buffer
	output, _, _ := newProgressOutput(io.Discard, &stream, false, clock.RealClock{})
	found := []typegen.Finding{{Message: "get: has no outputSchema"}}
	for _, findings := range [][]typegen.Finding{found, found, nil, found} {
		output.findings("orders", findings)
	}
	if want := strings.Repeat("orders: get: has no outputSchema\n", 2); stream.String() != want {
		t.Fatalf("printed %q, want %q", stream.String(), want)
	}
}

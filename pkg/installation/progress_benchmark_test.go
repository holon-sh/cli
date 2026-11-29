package installation

import (
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"k8s.io/utils/clock"
)

// Run with go test ./pkg/installation -run '^$' -bench '^BenchmarkTerminalProgress$' -benchmem.
// Update includes status publication and consumption. UpdateRender also builds the view
// on each message. Render measures a single frame, and Init includes startup and shutdown.
func BenchmarkTerminalProgress(b *testing.B) {
	for _, size := range []int{16, 128, 1024} {
		b.Run(fmt.Sprintf("apps=%d", size), func(b *testing.B) {
			titles := make([]string, size)
			for i := range titles {
				titles[i] = fmt.Sprintf("app-%04d", i)
			}
			order := rand.New(rand.NewPCG(1, 2)).Perm(size)
			seed := func(render bool) (*progressOutput, *benchmarkProgressModel) {
				output, model := newBenchmarkProgress(render)
				for _, index := range order {
					output.removed(titles[index])
				}
				return output, model
			}
			target := titles[size/2]
			b.Run("Init", func(b *testing.B) {
				b.ReportAllocs()
				var model *benchmarkProgressModel
				for b.Loop() {
					var output *progressOutput
					output, model = seed(false)
					if err := output.finish(nil, "Finished"); err != nil {
						b.Fatal(err)
					}
				}
				checkBenchmarkProgressFrame(b, model.Model.View().Content, titles, "")
			})
			for _, workload := range []struct {
				name   string
				render bool
			}{{"Update", false}, {"UpdateRender", true}} {
				b.Run(workload.name, func(b *testing.B) {
					output, model := seed(workload.render)
					b.ReportAllocs()
					failed := false
					for b.Loop() {
						failed = !failed
						if failed {
							output.failed(target, "unavailable")
						} else {
							output.removed(target)
						}
					}
					if err := output.finish(nil, "Finished"); err != nil {
						b.Fatal(err)
					}
					failedTitle := ""
					if failed {
						failedTitle = target
					}
					checkBenchmarkProgressFrame(b, model.Model.View().Content, titles, failedTitle)
				})
			}
			b.Run("Render", func(b *testing.B) {
				output, model := seed(false)
				if err := output.finish(nil, "Finished"); err != nil {
					b.Fatal(err)
				}
				var frame tea.View
				b.ReportAllocs()
				for b.Loop() {
					frame = model.Model.View()
				}
				checkBenchmarkProgressFrame(b, frame.Content, titles, "")
			})
		})
	}
}

// Keep Bubble Tea's message loop and OSC handling while excluding terminal IO
// and asynchronous spinner ticks from the timed work.
type benchmarkProgressModel struct {
	tea.Model
	render bool
}

func (m *benchmarkProgressModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m.Model, _ = m.Model.Update(msg)
	return m, nil
}

func (m *benchmarkProgressModel) View() tea.View {
	if m.render {
		return m.Model.View()
	}
	return tea.View{}
}

func newBenchmarkProgress(render bool) (*progressOutput, *benchmarkProgressModel) {
	output, _, _ := newProgressOutput(io.Discard, io.Discard, false, clock.RealClock{})
	model := &benchmarkProgressModel{Model: newProgressModel(), render: render}
	output.program = tea.NewProgram(model, tea.WithOutput(io.Discard), tea.WithInput(nil),
		tea.WithoutSignalHandler(), tea.WithoutRenderer(), tea.WithEnvironment([]string{"TERM=xterm-256color"}),
		tea.WithWindowSize(120, 40))
	output.renderer.Go(func() error {
		_, err := output.program.Run()
		return err
	})
	return output, model
}

func checkBenchmarkProgressFrame(b *testing.B, frame string, titles []string, failedTitle string) {
	b.Helper()
	var want strings.Builder
	for _, title := range titles {
		if title == failedTitle {
			fmt.Fprintf(&want, "  ✗ %s  failed: unavailable\n", title)
		} else {
			fmt.Fprintf(&want, "  ✓ %s  removed\n", title)
		}
	}
	want.WriteString("✓ Finished")
	if frame != want.String() {
		b.Fatalf("unexpected final frame with %d app rows", len(titles))
	}
}

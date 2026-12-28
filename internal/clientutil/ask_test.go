package clientutil

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestAskAfterACanceledQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdin, typed := io.Pipe()
		defer typed.Close()
		var prompt string
		shown := func() {}
		command, interrupt := context.WithCancel(t.Context())
		ask := Ask(command, stdin, writerFunc(func(p []byte) (int, error) { prompt = string(p); shown(); return len(p), nil }))
		question := &mcp.ElicitRequest{Params: &mcp.ElicitParams{Message: "Erase \x1b[8mtea?"}}

		asked, cancel := context.WithCancel(t.Context())
		shown = cancel
		if _, err := ask(asked, question); !errors.Is(err, context.Canceled) || prompt != "Erase [8mtea? [y/N] " {
			t.Errorf("a question its server canceled: err = %v, prompt %q", err, prompt)
		}
		synctest.Wait()
		shown = func() { go io.WriteString(typed, "y\n") }
		if answer, err := ask(t.Context(), question); err != nil || answer.Action != "accept" {
			t.Errorf("the question after it = %+v, %v", answer, err)
		}
		shown = interrupt
		if _, err := ask(t.Context(), question); !errors.Is(err, context.Canceled) {
			t.Errorf("a question the person interrupted: err = %v", err)
		}
	})
}

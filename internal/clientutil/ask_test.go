package clientutil

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestAskEndsWhenInterrupted(t *testing.T) {
	ctx, interrupt := context.WithCancel(t.Context())
	unanswered, _ := io.Pipe()
	var prompt string
	ask := Ask(ctx, unanswered, writerFunc(func(p []byte) (int, error) { prompt += string(p); interrupt(); return len(p), nil }))
	// A server on an older protocol asks in a request of its own, which the interrupt does not end.
	_, err := ask(t.Context(), &mcp.ElicitRequest{Params: &mcp.ElicitParams{Message: "Erase \x1b[8mtea?"}})
	if !errors.Is(err, context.Canceled) || prompt != "Erase [8mtea? [y/N] " {
		t.Errorf("err = %v, prompt %q", err, prompt)
	}
}

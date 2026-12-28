package clientutil

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestInterruptEndsAQuestion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdin, typed := io.Pipe()
		defer typed.Close()
		command, interrupt := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, interrupt)
		var prompt strings.Builder
		// A server on an older protocol asks with a context that an interrupt does not cancel.
		_, err := Ask(command, stdin, &prompt)(t.Context(), &mcp.ElicitRequest{Params: &mcp.ElicitParams{Message: "Erase \x1b[8mtea?"}})
		if !errors.Is(err, context.Canceled) || prompt.String() != "Erase [8mtea? [y/N] " {
			t.Errorf("err = %v, prompt %q", err, prompt.String())
		}
	})
}

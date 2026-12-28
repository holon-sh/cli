package installation

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/holon-sh/protocol"
)

func TestMemory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var set []any
		h := newRunHarness(t)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			assertOrigin(t, r, "dev."+testHost)
			set = append(set, toolArgs(r)["app"], toolArgs(r)["memory"])
			writeJSON(w, struct{}{})
		}, "set_app_memory")
		h.control.on(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"items": []protocol.SessionResponse{{Name: "dev-one", Apps: []protocol.App{{Name: "chat"}}}}})
		}, protocol.ToolListSessions)
		h.start(t)
		for _, tc := range []struct {
			args, out, err string
			set            []any
		}{
			{args: "set chat 1GiB", set: []any{"chat", "1Gi"}, out: "chat has 1GiB memory in every development session"},
			{args: "delete gone", set: []any{"gone", nil}, out: "gone has default memory"},
			{args: "set chat B", err: "the memory is empty"},
			{args: "set chta 1GiB", err: "app chta is not in any development session"},
			{args: "set chat 3GiB --env prod", err: "--set apps.memory.chat=2Gi"},
		} {
			set = nil
			var out bytes.Buffer
			err := executeCommand(t.Context(), append([]string{"memory"}, strings.Fields(tc.args)...), &out, nil, h.run)
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("memory %s: err = %v, want %q", tc.args, err, tc.err)
			}
			if !slices.Equal(set, tc.set) || !strings.Contains(out.String(), tc.out) {
				t.Errorf("memory %s: set %v, out %q", tc.args, set, out.String())
			}
		}
	})
}

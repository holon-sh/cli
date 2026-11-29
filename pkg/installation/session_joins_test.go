package installation

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holon-sh/protocol"
)

func BenchmarkSessionJoins(b *testing.B) {
	for _, size := range []int{8, 128, 1024, 4096} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var running, desired, selected []protocol.App
			var names, removed []string
			for i := range size {
				app := protocol.App{Name: fmt.Sprintf("app-%04d", size-1-i), Inherited: i%4 < 2}
				running = append(running, app)
				switch i % 4 {
				case 0, 2:
					desired = append(desired, app)
					names = append(names, app.Name)
					selected = append(selected, app)
				case 3:
					removed = append(removed, app.Name)
				}
			}
			slices.Reverse(desired)
			slices.Reverse(names)
			b.Run("RemovedApps", func(b *testing.B) {
				b.ReportAllocs()
				var got []string
				for b.Loop() {
					got = removedApps(running, desired)
				}
				if !slices.Equal(got, removed) {
					b.Fatal("removed app names differ")
				}
			})
			b.Run("NamedApps", func(b *testing.B) { benchmarkNamedApps(b, running, names, selected) })
			b.Run("NamedOne", func(b *testing.B) {
				benchmarkNamedApps(b, running, []string{running[1].Name}, running[1:2])
			})
			b.Run("ListEndpoints", func(b *testing.B) { benchmarkAppList(b, running, true, false) })
			b.Run("ListDeniedEgress", func(b *testing.B) { benchmarkAppList(b, running, false, true) })
			b.Run("ListBoth", func(b *testing.B) { benchmarkAppList(b, running, true, true) })
		})
	}
}

func benchmarkNamedApps(b *testing.B, apps []protocol.App, names []string, want []protocol.App) {
	b.Helper()
	b.ReportAllocs()
	var got []protocol.App
	for b.Loop() {
		got = namedApps(apps, names)
	}
	if !reflect.DeepEqual(got, want) {
		b.Fatal("selected apps differ")
	}
}

func benchmarkAppList(b *testing.B, apps []protocol.App, endpoints, denied bool) {
	b.Helper()
	session := protocol.SessionResponse{Name: "dev", Apps: slices.Clone(apps)}
	access := &protocol.AppAccess{Server: &protocol.AccessRule{}}
	want := []string{"SESSION EXPIRES APP URL SOURCE ACCESS EGRESS RESTRICTED"}
	for i, app := range session.Apps {
		session.Apps[i].Source, session.Apps[i].Access = true, access
		url, restriction := "-", ""
		if endpoints && i%4 != 3 {
			url = "https://dev.example/" + app.Name + "/mcp"
			session.Endpoints = append(session.Endpoints, protocol.SessionEndpoint{Name: app.Name, URL: url})
		}
		if denied && i%4 != 3 {
			host := app.Name + ".example"
			restriction = " " + host + ":443"
			session.DeniedEgress = append(session.DeniedEgress, protocol.DeniedEgress{
				App: app.Name, Egress: protocol.Egress{{Host: host, Ports: []int32{443}}},
			})
		}
		want = append(want, "dev - "+app.Name+" "+url+" source public any"+restriction)
	}
	slices.Reverse(session.Endpoints)
	slices.Reverse(session.DeniedEgress)

	b.ReportAllocs()
	var out bytes.Buffer
	sessions := []protocol.SessionResponse{session}
	for b.Loop() {
		out.Reset()
		if err := writeAppList(&out, sessions, time.Time{}); err != nil {
			b.Fatal(err)
		}
	}
	rows := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(rows) != len(want) {
		b.Fatalf("rendered %d lines, want %d", len(rows), len(want))
	}
	for i, row := range rows {
		if got := strings.Join(strings.Fields(row), " "); got != want[i] {
			b.Fatalf("line %d = %q, want %q", i+1, got, want[i])
		}
	}
}

package typegen

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"testing"
)

// TestEffects checks an app that calls another in each language. Its functions reach what does more than they declare
// through helpers of other files, and the same helpers are fine where the function declares as much.
func TestEffects(t *testing.T) {
	t.Parallel()
	id := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	tool := func(name, annotations string) Tool {
		return Tool{Name: name, Input: id, Output: id, Annotations: json.RawMessage(annotations)}
	}
	ledger := must(NewDocument(&Metadata{Identity: Identity{"example.com/ledger", "1.0.0"}, Schema: &Contract{Tasks: true, Tools: []Tool{
		tool("charge", `{"readOnlyHint":false,"destructiveHint":false}`),
		tool("look", `{"readOnlyHint":true}`),
		tool("refund-all", `{"readOnlyHint":false,"title":"{Refund}"}`),
		tool("unknown", ""),
	}}}))(t)
	metadata := &Metadata{Identity: Identity{"example.com/shop", "1.0.0"}, Requires: map[string]string{"the-ledger": ledger.Digest}}

	for _, tc := range []struct {
		target string
		app    func(*testing.T) string
		files  map[string]string
		want   string
	}{
		{TargetGo, func(t *testing.T) string { return goApp(t, "example.com/shop") }, map[string]string{
			"undo/undo.go": `package undo

import (
	"context"

	ledger "example.com/shop/holon/theledger"
)

type Saga struct{ Steps []func(context.Context) error }

func (s Saga) Back(ctx context.Context) error {
	return Refund(ctx)
}

func Refund(ctx context.Context) error {
	_, err := ledger.Client{}.RefundAll(ctx, ledger.RefundAllInput{Id: "1"})
	return err
}
`,
			"server.go": `package main

import (
	"context"

	ledger "example.com/shop/holon/theledger"
	"example.com/shop/undo"
	holon "github.com/holon-sh/sdk-go"
)

type in struct{ ID holon.TaskID ` + "`json:\"id\"`" + ` }

type job struct {
	ID    holon.TaskID    ` + "`json:\"id\"`" + `
	State holon.TaskState ` + "`json:\"state\"`" + `
}

type row struct{ ID string ` + "`json:\"id\"`" + ` }

var app = holon.NewApp(holon.AppConfig{Name: "com.example/shop", Version: "1.0.0", Description: "A shop."})

var client ledger.Client

func place(ctx context.Context, _ in) error {
	if _, err := (ledger.Client{}).Charge(ctx, ledger.ChargeInput{Id: "1"}); err != nil {
		return undo.Saga{}.Back(ctx)
	}
	_, err := ledger.Client{}.Unknown(ctx, ledger.UnknownInput{Id: "1"})
	return err
}

func start(ctx context.Context, _ in) (job, error) {
	_, err := ledger.Client{}.StartRefundAll(ctx, ledger.RefundAllInput{Id: "1"})
	return job{}, err
}

func wipe(ctx context.Context, _ in) error { return undo.Refund(ctx) }

func show(ctx context.Context, _ in) (string, error) {
	return "", look(ctx, client)
}

func look(ctx context.Context, client ledger.Client) error {
	_, err := client.Look(ctx, ledger.LookInput{Id: "1"})
	return err
}

func resetWith(client ledger.Client) func(context.Context, in) (string, error) {
	return func(ctx context.Context, _ in) (string, error) {
		_, err := client.RefundAll(ctx, ledger.RefundAllInput{Id: "1"})
		return "", err
	}
}

func tidy(ctx context.Context, of in) error {
	return wipe(ctx, of)
}

func peek(ctx context.Context, of in) (string, error) {
	_, err := ledger.Client{}.Charge(ctx, ledger.ChargeInput{Id: "1"})
	return "", err
}

func ask(ctx context.Context, _ in) (holon.Question, error) {
	return holon.Ask("Sure?"), undo.Refund(ctx)
}

func main() {
	app.Fn.Write("place", "Place.", holon.Void(place)).NonDestructive()
	app.Fn.Write("wipe", "Wipe.", holon.Void(wipe)).Confirm(ask)
	app.Fn.Write("reset", "Reset.", resetWith(client))
	app.Fn.Read("show", "Show.", show)
	gently := app.Fn.Write("tidy", "Tidy.", holon.Void(tidy))
	gently.NonDestructive()
	fn := app.Fn
	fn.Read("peek", "Peek.", peek)
	get := app.Fn.Read("get", "Get.", func(context.Context, in) (*job, error) { return nil, nil })
	app.Task(app.Fn.Write("start", "Start.", start).NonDestructive(), get).
		Cancel("stop", "Stop.", func(ctx context.Context, _ job) error {
			return undo.Refund(ctx)
		})
	app.Event("rows", "Rows.", func(ctx context.Context, of in, _ string) ([]row, error) {
		return nil, tidy(ctx, of)
	}, func(context.Context, in) (string, error) { return "", nil })
}
`,
		}, `undo/undo.go:16:28: place is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through Back, Refund)
server.go:33:28: start is declared non-destructive and calls the-ledger.refund-all, which may be destructive
server.go:56:9: tidy is declared non-destructive and calls wipe, which may be destructive
server.go:60:28: peek is declared read and calls the-ledger.charge, which is not read-only
server.go:83:15: rows is declared read and calls tidy, which is not read-only
undo/undo.go:16:28: wipe's confirm is declared read and calls the-ledger.refund-all, which may be destructive (through ask, Refund)
undo/undo.go:16:28: stop is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through Refund)
`},
		{TargetPy, pythonApp, map[string]string{
			"undo.py": `from holon.apps import Apps, apps


class Step:
    def __init__(self, ledger: Apps.the_ledger) -> None:
        self.ledger = ledger

    async def back(self) -> None:
        await self.ledger.refund_all(id="1")


class Saga(Step):
    steps = 1


async def refund() -> None:
    await apps.with_subject().the_ledger.refund_all(id="1")


STEPS = [refund]
`,
			"server.py": `from functools import partial
from typing import TypedDict

import undo
from holon.app import App, TaskId, TaskState, Working
from holon.apps import apps
from undo import refund as roll_back

app = App("com.example/shop", version="1.0.0", description="A shop.")


class Job(TypedDict):
    id: TaskId
    state: TaskState


async def sure(id: str) -> str:
    await undo.STEPS[0]()
    return "Sure?"


@app.fn.write(confirm=sure)
async def wipe(id: str) -> None:
    """Wipe."""
    await roll_back()


@app.fn(destructive=False)
async def place(id: str) -> None:
    """Place."""
    saga = undo.Saga(apps.the_ledger)
    try:
        await apps.the_ledger.charge(id=id)
    except Exception:
        await saga.back()
    await apps.the_ledger.unknown(id=id)
    print("é", apps.the_ledger.refund_all.prepare(id=id))


@app.fn.read
async def show(id: str) -> str:
    """Show."""
    return (await apps.the_ledger.look(id=id))["id"]


@app.fn(destructive=False)
async def tidy(id: str) -> None:
    """Tidy."""
    await wipe(id)


@app.fn.read
async def peek(id: str) -> str:
    """Peek."""
    return f"é{(await partial(apps.the_ledger.charge, id=id)())['id']}"


@app.fn.read
def get(id: TaskId) -> Job:
    """Get."""
    from holon.app import Failed as roll_back

    print(roll_back)
    return {"id": id, "state": Working()}


@app.task(get=get)
@app.fn.write(destructive=False)
async def start(id: str) -> Job:
    """Start."""
    await apps.the_ledger.refund_all.start(id=id)
    return get(TaskId.new())


@start.cancel
async def stop(job: Job) -> None:
    """Stop."""
    await roll_back()


async def now() -> str | None:
    await tidy("1")
    return None


@app.event(now=now)
async def rows(since: str | None) -> list[Job]:
    """Rows."""
    return []
`,
		}, `undo.py:17:11: wipe's confirm is declared read and calls the-ledger.refund-all, which may be destructive (through sure, STEPS, refund)
undo.py:9:15: place is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through back)
server.py:49:11: tidy is declared non-destructive and calls wipe, which may be destructive
server.py:55:32: peek is declared read and calls the-ledger.charge, which is not read-only
server.py:71:11: start is declared non-destructive and calls the-ledger.refund-all, which may be destructive
undo.py:17:11: stop is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through refund)
server.py:82:11: rows's now is declared read and calls tidy, which is not read-only (through now)
`},
		{TargetTS, typeScriptApp, map[string]string{
			"package.json": `{"type":"module","dependencies":{"holon-sh":"^0.0.1"},"imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}`,
			"undo.ts": `import { apps, type Apps } from "#holon-sh";
export class Saga {
  constructor(private readonly ledger: Apps["the-ledger"]) {}
  async back(): Promise<void> {
    await this.ledger["refund-all"]({ id: "1" });
  }
  look = async (): Promise<void> => {
    await this.ledger.look({ id: "1" });
  };
}
export async function refund(): Promise<void> {
  const { "refund-all": all } = apps.withSubject()["the-ledger"];
  await all({ id: "1" });
}
export const steps = { refund, look: () => new Saga(apps["the-ledger"]).look() };
`,
			"server.ts": `import { apps } from "#holon-sh";
import { App, newTaskId, type TaskId, type TaskState } from "holon-sh";
import * as undo from "./undo.ts";
import { refund as rollBack, Saga } from "./undo.ts";
const app = new App({ name: "com.example/shop", version: "1.0.0", description: "A shop." });
export default app;
interface Job { id: TaskId; state: TaskState }
const ledger = apps["the-ledger"];

/** Wipe. */
export const wipe = app.fn(async (_: { id: string }): Promise<void> => {
  await rollBack();
}, {
  confirm: async () => {
    await undo.steps.refund();
    return "Sure?";
  },
});
/** Place. */
export const place = app.fn(async ({ id }: { id: string }): Promise<void> => {
  const saga = new Saga(ledger);
  await ledger.charge({ id }).catch(() => saga.back());
  await ledger.unknown({ id });
  console.log(ledger["refund-all"].prepare({ id }));
}, { destructive: false });
/** Show. */
export const show = app.fn.read(async ({ id }: { id: string }): Promise<string> => {
  const steps: (typeof rollBack)[] = [undo.steps.look];
  await steps[0]?.();
  return (await ledger.look({ id })).id;
});
/** Tidy. */
export const tidy = app.fn(async (_: { id: string }): Promise<void> => {
  await Promise.all([rollBack].map(each => each()));
}, { destructive: false });
/** Peek. */
export const peek = app.fn.read(async ({ id }: { id: string }): Promise<string> => (await ledger.charge({ id })).id);
/** Get. */
export const get = app.fn.read((_: { id: TaskId }): Job | null => null);
/** Start. */
export const start = app.task(app.fn(async (): Promise<Job> => {
  await ledger["refund-all"]["start"]({ id: "1" });
  return { id: newTaskId(), state: { status: "working" } };
}, { destructive: false }), { get });
/** Stop. */
export const stop = start.cancel(async () => {
  await rollBack();
});
/** Rows. */
export const rows = app.event({
  now: async (): Promise<null> => {
    await tidy({ id: "1" });
    return null;
  },
  poll: async (): Promise<{ id: number }[]> => [],
});
`,
		}, `undo.ts:12:11: wipe's confirm is declared read and calls the-ledger.refund-all, which may be destructive (through refund, refund)
undo.ts:5:23: place is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through back)
undo.ts:12:11: tidy is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through refund)
server.ts:37:98: peek is declared read and calls the-ledger.charge, which is not read-only
server.ts:42:16: start is declared non-destructive and calls the-ledger.refund-all, which may be destructive
undo.ts:12:11: stop is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through refund)
server.ts:52:11: rows is declared read and calls tidy, which is not read-only
`},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			app := tc.app(t)
			ok(t, writeSlot(app, tc.target, must((&preparedConsumer{Name: "shop"}).clients(tc.target, metadata, map[string]*Document{ledger.Digest: ledger}))(t)))
			for name, content := range tc.files {
				put(t, app, filepath.FromSlash(name), content)
			}
			output, err := check(t, app)
			if got := regexp.MustCompile(`(?m)^Success: .*\n`).ReplaceAllString(output, ""); err == nil || got != tc.want {
				t.Errorf("check: %v\n%s", err, output)
			}
		})
	}
}

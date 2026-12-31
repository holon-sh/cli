package typegen

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"regexp"
	"testing"
)

// generateLedger gives app the client of a ledger, as the-ledger.
func generateLedger(t *testing.T, app, target string) {
	t.Helper()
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
	ok(t, writeSlot(app, target, must((&preparedConsumer{Name: "shop"}).clients(target, metadata, map[string]*Document{ledger.Digest: ledger}))(t)))
}

// TestEffects checks an app that calls another in each language. Its functions reach what does more than they declare
// through helpers of other files, and the same helpers are fine where the function declares as much.
func TestEffects(t *testing.T) {
	t.Parallel()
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
	_, err := ledger.Client{}.RefundAll(ctx, ledger.RefundAllInput{ID: "1"})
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
	if _, err := (ledger.Client{}).Charge(ctx, ledger.ChargeInput{ID: "1"}); err != nil {
		return undo.Saga{}.Back(ctx)
	}
	_, err := ledger.Client{}.Unknown(ctx, ledger.UnknownInput{ID: "1"})
	return err
}

func start(ctx context.Context, _ in) (job, error) {
	_, err := ledger.Client{}.StartRefundAll(ctx, ledger.RefundAllInput{ID: "1"})
	return job{}, err
}

func wipe(ctx context.Context, _ in) error { return undo.Refund(ctx) }

func show(ctx context.Context, _ in) (string, error) {
	return "", look(ctx, client)
}

func look(ctx context.Context, client ledger.Client) error {
	_, err := client.Look(ctx, ledger.LookInput{ID: "1"})
	return err
}

func resetWith(client ledger.Client) func(context.Context, in) (string, error) {
	return func(ctx context.Context, _ in) (string, error) {
		_, err := client.RefundAll(ctx, ledger.RefundAllInput{ID: "1"})
		return "", err
	}
}

func tidy(ctx context.Context, of in) error {
	return wipe(ctx, of)
}

func peek(ctx context.Context, of in) (string, error) {
	_, err := ledger.Client{}.Charge(ctx, ledger.ChargeInput{ID: "1"})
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
		}, `undo.ts:12:11: wipe's confirm is declared read and calls the-ledger.refund-all, which may be destructive (through refund, all)
undo.ts:5:23: place is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through back)
undo.ts:12:11: tidy is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through refund, all)
server.ts:37:98: peek is declared read and calls the-ledger.charge, which is not read-only
server.ts:42:16: start is declared non-destructive and calls the-ledger.refund-all, which may be destructive
undo.ts:12:11: stop is declared non-destructive and calls the-ledger.refund-all, which may be destructive (through refund, all)
server.ts:52:11: rows is declared read and calls tidy, which is not read-only
`},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			app := tc.app(t)
			generateLedger(t, app, tc.target)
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

// TestEffectsOfWhatAnAppKeeps checks functions that reach a refund through the app's variables, fields and interfaces, and
// the names of which begin with bad. The others share code or values with them, and reach none.
func TestEffectsOfWhatAnAppKeeps(t *testing.T) {
	t.Parallel()
	for target, tc := range map[string]struct {
		app   func(*testing.T) string
		files map[string]string
	}{
		TargetGo: {func(t *testing.T) string { return goApp(t, "example.com/shop") }, map[string]string{"server.go": `package main

import (
	"context"
	"errors"
	"maps"
	"slices"

	ledger "example.com/shop/holon/theledger"
	holon "github.com/holon-sh/sdk-go"
)

type (
	none  struct{}
	undo  = func(context.Context) error
	titled interface {
		Clear(context.Context) error
		Title() string
	}
	title struct{ store }
	store interface{ Clear(context.Context) error }
	real  struct{}
	fake  struct{}
	saga  struct {
		store store
		steps []undo
		made  undo
		said  error
	}
)

// unlike has only one method of a tidier, and unlikely has another Tidy. refunder is what the app needs of a generated client.
type (
	tidier interface {
		Look()
		Tidy(context.Context, wish) error
	}
	wish     struct{}
	unlike   struct{}
	unlikely struct{}
	refunder interface {
		RefundAll(context.Context, ledger.RefundAllInput) (ledger.RefundAllOutput, error)
	}
)

var refunds refunder = ledger.Client{}

// closer is generic, so the type of an argument is known only where it is used.
type (
	closer[T any] interface {
		Close(context.Context, T) error
	}
	closing struct{}
	id      = string
	wiper   interface {
		Wipe(context.Context, []id, func(n int)) error
	}
	saver       interface{ Save(context.Context, wish) error }
	box[T any]  struct{}
	embedded    struct{ box[wish] }
)

var (
	wipes wiper = closing{}
	saves saver = embedded{}
)

func (closing) Wipe(ctx context.Context, _ []string, _ func(int)) error { return real{}.Clear(ctx) }
func (box[T]) Save(ctx context.Context, _ T) error                      { return real{}.Clear(ctx) }

func (closing) Close(ctx context.Context, _ string) error { return real{}.Clear(ctx) }

var (
	closes closer[string] = closing{}
	queue                 = make(chan undo, 1)
	sent                  = make(chan undo, 1)
	nested                = map[string]map[string]undo{"a": {}}
)

// rows are functions in a table, which has no names of its fields, and order is what a call that refunds returns.
type (
	row   struct{ clear, look undo }
	order struct{ total int }
)

var (
	rows   = []row{{real{}.Clear, fake{}.Clear}}
	totals [1]int
)

func (order) show() error { return nil }

func refunded(ctx context.Context) order {
	_ = real{}.Clear(ctx)
	return order{}
}

func (unlike) Tidy(ctx context.Context, _ wish) error { return real{}.Clear(ctx) }
func (unlikely) Tidy(ctx context.Context) error       { return real{}.Clear(ctx) }
func (unlikely) Look()                                {}
func (fake) Tidy(context.Context, wish) error         { return nil }
func (fake) Look()                                    {}

var tidy tidier = fake{}

func (title) Title() string { return "" }

func loaded() func(func(undo, error) bool) {
	return func(yield func(undo, error) bool) { yield(real{}.Clear, nil) }
}

func names(of map[string]map[string]undo) []string { return slices.Collect(maps.Keys(of)) }

var wrapped titled = title{real{}}

func (real) Clear(ctx context.Context) error {
	_, err := ledger.Client{}.RefundAll(ctx, ledger.RefundAllInput{ID: "1"})
	return err
}
func (fake) Clear(context.Context) error { return nil }

func making(s store) undo { return func(ctx context.Context) error { return s.Clear(ctx) } }

func retry(ctx context.Context, do undo) error {
	_ = do(ctx)
	return do(ctx)
}

var kept = &saga{store: real{}}

func setUp(ctx context.Context) {
	nested["a"]["b"] = real{}.Clear
	_, _ = context.Cause(ctx).(interface{ Timeout() bool })
	sent <- real{}.Clear
	kept.steps = append(kept.steps, real{}.Clear)
	kept.made = making(real{})
	kept.said = retry(ctx, real{}.Clear)
}

func main() {
	setUp(context.Background())
	app := holon.NewApp(holon.AppConfig{Name: "com.example/shop", Version: "1.0.0", Description: "A shop."})
	local := func(ctx context.Context, _ none) error { return real{}.Clear(ctx) }
	app.Fn.Read("badLocal", "", holon.Void(local))
	clear := real{}.Clear
	app.Fn.Read("badCapture", "", holon.Void(func(ctx context.Context, _ none) error { return clear(ctx) }))
	app.Fn.Read("tidies", "", holon.Void(func(ctx context.Context, _ none) error { return tidy.Tidy(ctx, wish{}) }))
	app.Fn.Read("badInterface", "", holon.Void(func(ctx context.Context, _ none) error { return kept.store.Clear(ctx) }))
	app.Fn.Read("badList", "", holon.Void(func(ctx context.Context, _ none) error { return kept.steps[0](ctx) }))
	app.Fn.Read("badResult", "", holon.Void(func(ctx context.Context, _ none) error { return kept.made(ctx) }))
	for _, row := range rows {
		app.Fn.Read("badRow", "", holon.Void(func(ctx context.Context, _ none) error { return row.clear(ctx) }))
		app.Fn.Read("looksInRow", "", holon.Void(func(ctx context.Context, _ none) error { return row.look(ctx) }))
	}
	for _, each := range []undo{real{}.Clear} {
		app.Fn.Read("badEach", "", holon.Void(func(ctx context.Context, _ none) error { return each(ctx) }))
	}
	queue <- real{}.Clear
	app.Fn.Read("badQueue", "", holon.Void(func(ctx context.Context, _ none) error { return (<-queue)(ctx) }))
	app.Fn.Read("badGeneric", "", holon.Void(func(ctx context.Context, _ none) error { return closes.Close(ctx, "") }))
	app.Fn.Read("badAliased", "", holon.Void(func(ctx context.Context, _ none) error { return wipes.Wipe(ctx, nil, nil) }))
	app.Fn.Read("badBox", "", holon.Void(func(ctx context.Context, _ none) error { return saves.Save(ctx, wish{}) }))
	app.Fn.Read("badWrapped", "", holon.Void(func(ctx context.Context, _ none) error { return wrapped.Clear(ctx) }))
	for _, each := range slices.Backward([]undo{real{}.Clear}) {
		app.Fn.Read("badBackward", "", holon.Void(func(ctx context.Context, _ none) error { return each(ctx) }))
	}
	for each := range maps.Values(map[string]undo{"a": real{}.Clear}) {
		app.Fn.Read("badValues", "", holon.Void(func(ctx context.Context, _ none) error { return each(ctx) }))
	}
	for each, err := range loaded() {
		app.Fn.Read("badLoaded", "", holon.Void(func(ctx context.Context, _ none) error { return errors.Join(err, each(ctx)) }))
	}
	for i := range len(rows) {
		app.Fn.Read("counts", "", func(context.Context, none) (int, error) { return i, nil })
	}
	for _, name := range names(nested) {
		app.Fn.Read("names", "", func(context.Context, none) (string, error) { return name, nil })
	}
	for key := range map[wish]undo{{}: real{}.Clear} {
		app.Fn.Read("keys", "", func(context.Context, none) (wish, error) { return key, nil })
	}
	app.Fn.Read("badNested", "", holon.Void(func(ctx context.Context, _ none) error { return nested["a"]["b"](ctx) }))
	close(sent)
	for each := range sent {
		app.Fn.Read("badSent", "", holon.Void(func(ctx context.Context, _ none) error { return each(ctx) }))
	}
	app.Fn.Read("badReceiver", "", holon.Void(func(ctx context.Context, _ none) error { return refunded(ctx).show() }))
	app.Fn.Read("badTarget", "", func(ctx context.Context, _ none) (int, error) {
		totals[refunded(ctx).total] = 1
		return totals[0], nil
	})
	app.Fn.Read("badClient", "", holon.Void(func(ctx context.Context, _ none) error {
		_, err := refunds.RefundAll(ctx, ledger.RefundAllInput{ID: "1"})
		return err
	}))
	app.Fn.Read("retries", "", holon.Void(func(ctx context.Context, _ none) error { return retry(ctx, fake{}.Clear) }))
	app.Fn.Read("shows", "", func(context.Context, none) (string, error) { return kept.said.Error(), nil })
}
`}},
		TargetPy: {pythonApp, map[string]string{"names.py": "from clearing import clear as tidy\n\n__all__ = [\"tidy\"]\n", "clearing.py": `from holon.apps import apps


async def clear() -> None:
    await apps.the_ledger.refund_all(id="1")
`, "server.py": `import asyncio
from collections.abc import Awaitable, Callable, Iterator
from contextlib import contextmanager
from dataclasses import dataclass, field
from typing import Protocol

import names
from holon.app import App
from holon.apps import apps

app = App("com.example/shop", version="1.0.0", description="A shop.")
type Undo = Callable[[], Awaitable[object]]
refund = apps.the_ledger.refund_all


class Store(Protocol):
    label: str

    async def clear(self) -> str: ...


class Base:
    def __init__(self) -> None:
        self.label = ""

    async def clear(self) -> str:
        return (await refund(id="1"))["id"]


class Real(Base):
    pass


class Refunds(Protocol):
    async def refund_all(self, *, id: str) -> object: ...


class Closing(Protocol):
    async def close(self) -> object:
        return await refund(id="1")


class Door(Closing): ...


class Quiet:
    async def quit(self) -> str:
        return ""


class Loud(Quiet):
    async def quit(self) -> str:
        return await Real().clear()


class Keeping(Protocol):
    kept: Undo


class Kept:
    kept: Undo


@dataclass
class Made:
    value: object = field(default_factory=lambda: refund(id="1"))


class Cache(Protocol):
    def get(self, name: str) -> str: ...

    async def clear(self) -> str: ...


class Memory:
    def get(self, name: str) -> str:
        return name

    async def clear(self) -> str:
        return ""


refunds: Refunds = apps.the_ledger
quiet: Quiet = Loud()
kept = Kept()
keeping: Keeping = kept
cache: Cache = Memory()


class Fake:
    async def clear(self) -> str:
        return ""

    async def tidy(self) -> None:
        pass


class Tidying:
    async def tidy(self) -> None:
        await refund(id="1")


@dataclass
class Step:
    undo: Undo
    said: str = ""


@dataclass
class Labelled(Step):
    label: str = ""


labelled = Labelled(Real().clear, "", "label")


class Saga:
    made: Undo | None = None

    def __init__(self, store: Store) -> None:
        self.store = store
        self.said = ""


def making(store: Base) -> Undo:
    async def later() -> None:
        await store.clear()

    return later


async def retry(do: Callable[[], Awaitable[str]]) -> str:
    await do()
    return await do()


by_name: dict[str, Undo] = {}
by_name |= {"clear": Real().clear}
harmless_by_name = {"fake": Fake().clear}
step = Step(Real().clear)
saga = Saga(Real())


class Order:
    total = 1

    def show(self) -> str:
        return ""


class Till:
    @property
    def order(self) -> Order:
        asyncio.ensure_future(Real().clear())
        return Order()

    @property
    def paid(self) -> bool:
        return False

    @paid.setter
    def paid(self, paid: bool) -> None:
        asyncio.ensure_future(Real().clear())


@contextmanager
def lending() -> Iterator[Undo]:
    yield Real().clear


with lending() as lent:
    pass


async def refunded() -> Order:
    await Real().clear()
    return Order()


looped: Undo = Fake().clear
for looped in [Real().clear]:
    pass


async def set_up() -> None:
    kept.kept = Real().clear
    saga.made = making(Real())
    saga.said = await retry(Real().clear)
    step.said = await asyncio.wait_for(Real().clear(), 1)


@app.fn.read
async def bad_protocol() -> None:
    """Clear."""
    await saga.store.clear()


@app.fn.read
async def bad_client() -> None:
    """Clear."""
    await refunds.refund_all(id="1")


@app.fn.read
async def bad_default() -> None:
    """Clear."""
    await Door().close()


@app.fn.read
async def bad_overridden() -> None:
    """Clear."""
    await quiet.quit()


@app.fn.read
async def bad_field() -> None:
    """Clear."""
    await keeping.kept()


@app.fn.read
async def bad_factory() -> None:
    """Clear."""
    Made()


@app.fn.read
async def bad_receiver() -> str:
    """Clear."""
    return (await refunded()).show()


@app.fn.read
async def bad_property() -> str:
    """Clear."""
    return Till().order.show()


@app.fn.read
async def bad_setter() -> None:
    """Clear."""
    Till().paid = True


@app.fn.read
async def bad_lent() -> None:
    """Clear."""
    await lent()


@app.fn.read
async def bad_target() -> None:
    """Clear."""
    (await refunded()).total = 2


@app.fn.read
async def bad_loop() -> None:
    """Clear."""
    await looped()


@app.fn.read
async def bad_dataclass() -> None:
    """Clear."""
    await step.undo()


@app.fn.read
async def bad_inherited() -> None:
    """Clear."""
    await labelled.undo()


@app.fn.read
async def bad_lookup(name: str) -> None:
    """Clear."""
    if undo := by_name.get(name):
        await undo()


@app.fn.read
async def bad_result() -> None:
    """Clear."""
    if saga.made:
        await saga.made()


@app.fn.read
async def bad_alias() -> None:
    """Clear."""
    await refund.start(id="1")


@app.fn.read
async def bad_renamed() -> None:
    """Clear."""
    await names.tidy()


@app.fn.read
async def tidies() -> None:
    """Tidy."""
    await Fake().tidy()


@app.fn.read
async def clears() -> None:
    """Clear."""
    await cache.clear()


@app.fn.read
async def retries() -> str:
    """Retry."""
    return await retry(Fake().clear)


@app.fn.read
async def looks_up(name: str) -> None:
    """Look."""
    if undo := harmless_by_name.get(name):
        await undo()


@app.fn.read
async def shows() -> str:
    """Show."""
    return saga.said + step.said


@app.fn.read
async def looks() -> str:
    """Look."""
    return (await refund.task("1").status()).status
`}},
		TargetTS: {typeScriptApp, map[string]string{
			"package.json": `{"type":"module","dependencies":{"holon-sh":"^0.0.1"},"imports":{"#holon-sh":"./generated/holon-sh/index.mjs"}}`,
			"server.ts": `import { apps } from "#holon-sh";
import { App } from "holon-sh";
const app = new App({ name: "com.example/shop", version: "1.0.0", description: "A shop." });
export default app;
type Undo = () => Promise<string>;
interface Store { clear(): Promise<string>; label?: string }
interface Kept { undo: Undo; said?: string }
const ledger = apps["the-ledger"], refund = ledger["refund-all"];
class Real { async clear(): Promise<string> { return (await refund({ id: "1" })).id; } }
class Fake { async clear(): Promise<string> { return ""; } }
abstract class Closing { abstract close(): Promise<string> }
class Refunding extends Closing { close(): Promise<string> { return clear(); } }
const closing: Closing = new Refunding();
const real = new Real(), clear: Undo = () => real.clear();
class Order { total = 1; show(): string { return ""; } }
const refunded = async (): Promise<Order> => { await clear(); return new Order(); };
class Refunded { value = clear(); }
class Hidden { #clear(): Promise<string> { return clear(); } run(): Promise<string> { return this.#clear(); } }
class Outer { get order(): Order { void clear(); return new Order(); } }
interface Refunds { "refund-all"(input: { id: string }): Promise<unknown> }
const refunds: Refunds = ledger;
class Quiet { quit(): Promise<string> { return new Fake().clear(); } }
class Loud extends Quiet { override quit(): Promise<string> { return clear(); } }
const quiet: Quiet = new Loud();
interface Reads { get(name: string): string }
interface Cache extends Reads { clear(): Promise<string> }
const cache: Cache = { get: name => name, clear: () => new Fake().clear() };
interface Invoice { "refund-all"?: string }
const invoice: Invoice = {};
interface Named { get action(): Undo }
class Acting { get action(): Undo { return clear; } }
const named: Named = new Acting(), totals: number[] = [];
let looped: Undo = () => new Fake().clear();
for (const [, each] of Object.entries({ clear })) looped = each;
class Step { constructor(readonly kept: Kept) {} }
class Saga {
  said = "";
  last?: Undo;
  made?: Undo;
  constructor(readonly store: Store) {}
  get first(): Step { return new Step({ undo: clear }); }
}
const making = (store: Store): Undo => { const later = () => store.clear(); return later; };
const retry = async (run: Undo): Promise<string> => { await run(); return await run(); };
let lazily: Undo | undefined;
lazily ??= clear;
const table: Record<string, Undo> = { clear }, byName = new Map([["clear", clear]]), harmless = new Map([["fake", () => new Fake().clear()]]);
const saga = new Saga(new Real()), step = new Step({ undo: clear }), literal: Store = { clear };
export async function setUp(): Promise<void> {
  saga.last = clear;
  saga.made = making(new Real());
  saga.said = await retry(clear);
  step.kept.said = String(await Promise.all([clear()]));
}
export const badInterface = app.fn.read(async (): Promise<void> => { await saga.store.clear(); });
export const badAbstract = app.fn.read(async (): Promise<void> => { await closing.close(); });
export const badReceiver = app.fn.read(async (): Promise<string> => (await refunded()).show());
export const badPrivate = app.fn.read(async (): Promise<void> => { await new Hidden().run(); });
export const badThroughGetter = app.fn.read(async (): Promise<string> => new Outer().order.show());
export const badClient = app.fn.read(async (): Promise<void> => { await refunds["refund-all"]({ id: "1" }); });
export const badOverridden = app.fn.read(async (): Promise<void> => { await quiet.quit(); });
export const badTarget = app.fn.read(async (): Promise<void> => { totals[(await refunded()).total] = 1; });
export const badConstructed = app.fn.read(async (): Promise<void> => { new Refunded(); });
export const badAccessor = app.fn.read(async (): Promise<void> => { await named.action(); });
export const badLoop = app.fn.read(async (): Promise<void> => { await looped(); });
export const badLiteral = app.fn.read(async (): Promise<void> => { await literal.clear(); });
export const badField = app.fn.read(async (): Promise<void> => { await saga.last?.(); });
export const badOptions = app.fn.read(async (): Promise<void> => { const { undo } = step.kept; await undo(); });
export const badTable = app.fn.read(async ({ name }: { name: string }): Promise<void> => { await table[name]?.(); });
export const badLookup = app.fn.read(async ({ name }: { name: string }): Promise<void> => { await byName.get(name)?.(); });
export const badResult = app.fn.read(async (): Promise<void> => { await saga.made?.(); });
export const badGetter = app.fn.read(async (): Promise<void> => { console.log(saga.first.kept); });
export const badAlias = app.fn.read(async (): Promise<void> => { await refund.start({ id: "1" }); });
export const badLazily = app.fn.read(async (): Promise<void> => { await lazily?.(); });
export const retries = app.fn.read(async (): Promise<string> => retry(() => new Fake().clear()));
export const clears = app.fn.read(async (): Promise<string> => (await cache.clear()) + (invoice["refund-all"] ?? ""));
export const looksUp = app.fn.read(async ({ name }: { name: string }): Promise<void> => { await harmless.get(name)?.(); });
export const shows = app.fn.read(async (): Promise<string> => saga.said + step.kept.said);
export const looks = app.fn.read(async (): Promise<void> => { console.log(refund.prepare({ id: "1" }), await refund.task("1").status()); });
`}},
	} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			app := tc.app(t)
			generateLedger(t, app, target)
			want := map[string]bool{}
			for name, content := range tc.files {
				put(t, app, name, content)
				for _, found := range regexp.MustCompile(`(?m)^(?:async def |export const |\t+app\.Fn\.Read\(")(bad\w+)`).FindAllStringSubmatch(content, -1) {
					want[found[1]] = true
				}
			}
			output, err := check(t, app)
			got := map[string]bool{}
			for _, found := range regexp.MustCompile(`(?m): (\w+) is declared `).FindAllStringSubmatch(output, -1) {
				got[found[1]] = true
			}
			if err == nil || len(want) == 0 || !maps.Equal(got, want) {
				t.Errorf("refused %v, want %v: %v\n%s", got, want, err, output)
			}
		})
	}
}

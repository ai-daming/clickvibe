import { test } from "node:test";
import assert from "node:assert/strict";

// Import pi-tools.mjs with a fake fetch injected via globalThis.
const realFetch = globalThis.fetch;

async function loadExtension(pi) {
  Object.assign(process.env, {
    CLICKVIBE_MCP: "http://127.0.0.1:1/rpc", CLICKVIBE_TOOLS: "[]", CLICKVIBE_STEER: "1",
  });
  const handlers = {};
  const mod = await import("./pi-tools.mjs");
  mod.default({
    on: (ev, fn) => { (handlers[ev] ??= []).push(fn); },
    registerTool: () => {},
  });
  return handlers;
}

// Real Pi 1.7.0 context/turn_end event shapes.
const turnEnd = entries => ({ outcome: "completed", entries });
const contextEvent = messages => ({ messages });

test("steering: original turn_end entry preserved, batch appended once", async () => {
  const calls = [];
  globalThis.fetch = async (_url, init) => {
    calls.push(JSON.parse(init.body));
    return {
      ok: true,
      json: async () => ({ jsonrpc: "2.0", id: calls[calls.length - 1].id, result: { id: "1", body: "user — hello" } }),
    };
  };
  const handlers = await loadExtension();
  const takeHandlers = handlers["turn_end"];
  const ctxHandlers = handlers["context"];
  assert.ok(takeHandlers?.length === 1 && ctxHandlers?.length === 1, "handlers registered once");

  const original = { type: "text", content: "original" };
  const out = await takeHandlers[0](turnEnd([original]));
  assert.equal(out.continue, true);
  assert.equal(out.entries.length, 2);
  assert.equal(out.entries[0], original, "original entry untouched");
  assert.deepEqual(out.entries[1], {
    type: "custom_message", customType: "team", details: { batch: "1" }, content: "user — hello", display: false,
  });

  // The batch entered the model context: confirm happens, spool stays server-side.
  await ctxHandlers[0](contextEvent([
    { role: "assistant", content: [{ type: "text", text: "thinking" }] },
    { role: "custom", customType: "team", details: { batch: "1" }, content: "user — hello" },
  ]));
  assert.equal(calls.length, 2);
  assert.equal(calls[1].method, "clickvibe/steer/confirm");
  assert.deepEqual(calls[1].params, { id: "1" });

  // Empty batch: id or body missing means nothing is appended and no continue.
  globalThis.fetch = async (_url, init) => {
    calls.push(JSON.parse(init.body));
    return { ok: true, json: async () => ({ jsonrpc: "2.0", id: JSON.parse(init.body).id, result: { id: "2", body: "" } }) };
  };
  const empty = await takeHandlers[0](turnEnd([original]));
  assert.equal(empty, undefined, "empty batch must not continue");
  assert.equal(calls[calls.length - 1].method, "clickvibe/steer/take");

  globalThis.fetch = realFetch;
});

test("steering: context without matching batch never confirms; confirm failure keeps claim", async () => {
  const calls = [];
  globalThis.fetch = async (_url, init) => {
    const req = JSON.parse(init.body);
    calls.push(req);
    if (req.method === "clickvibe/steer/confirm") throw new Error("endpoint down");
    return { ok: true, json: async () => ({ jsonrpc: "2.0", id: req.id, result: { id: "7", body: "lead — go" } }) };
  };
  const handlers = await loadExtension();
  const take = handlers["turn_end"][0];
  const ctx = handlers["context"][0];

  const out = await take(turnEnd([]));
  assert.equal(out.continue, true);

  // Batch not yet in context: no confirm attempted.
  await ctx(contextEvent([{ role: "user", content: [] }]));
  assert.equal(calls.length, 1);

  // Batch in context but endpoint fails: no throw, claim stays for retry.
  await ctx(contextEvent([{ role: "custom", customType: "team", details: { batch: "7" }, content: "lead — go" }]));
  assert.equal(calls.length, 2, "confirm attempted exactly once per context pass");

  // A different batch id never matches.
  await ctx(contextEvent([{ role: "custom", customType: "team", details: { batch: "9" }, content: "lead — go" }]));
  assert.equal(calls.length, 2, "no confirm for a foreign batch id");

  // Retry after the endpoint recovers confirms and clears the outstanding claim.
  globalThis.fetch = async (_url, init) => {
    const req = JSON.parse(init.body);
    calls.push(req);
    return { ok: true, json: async () => ({ jsonrpc: "2.0", id: req.id, result: {} }) };
  };
  await ctx(contextEvent([{ role: "custom", customType: "team", details: { batch: "7" }, content: "lead — go" }]));
  assert.equal(calls[calls.length - 1].method, "clickvibe/steer/confirm");

  globalThis.fetch = realFetch;
});

test("steering: no sensitive output on take failure, turn result untouched", async () => {
  const errors = [];
  const origError = console.error;
  console.error = (...a) => errors.push(a.join(" "));
  globalThis.fetch = async () => { throw new Error("ECONNREFUSED http://127.0.0.1:1/rpc secret-body"); };
  const handlers = await loadExtension();
  const take = handlers["turn_end"][0];
  try {
    const out = await take(turnEnd([{ type: "text", content: "x" }]));
    assert.equal(out, undefined, "no continue on failure");
    assert.equal(errors.length, 1);
    assert.equal(errors[0], "steering take failed", "diagnostic leaks nothing");
  } finally {
    console.error = origError;
    globalThis.fetch = realFetch;
  }
});

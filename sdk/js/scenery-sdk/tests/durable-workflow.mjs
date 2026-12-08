import assert from "node:assert/strict";
import { once } from "node:events";
import { mkdtempSync, rmSync } from "node:fs";
import { connect as connectHTTP2, createServer } from "node:http2";
import { connect as connectUnix } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { SuspendedError, WaitTimeoutError, serve, standaloneContext } from "../worker.mjs";

// 1. Standalone context runs step/sleep directly.
const standalone = standaloneContext();
let standaloneRuns = 0;
assert.equal(await standalone.step("direct", () => { standaloneRuns++; return 42; }), 42);
assert.equal(standaloneRuns, 1);
await standalone.sleep("short", 1);

// 2. Full UDS HTTP/2 worker suspension + replay test.
const dir = mkdtempSync(join(tmpdir(), "scenery-js-wf-"));
const hostSocket = join(dir, "host.sock");
const workerSocket = join(dir, "worker.sock");
const token = "js-sdk-workflow-test-token-at-least-32-chars";

const steps = new Map();
let sleepResolved = false;
let eventMode = "suspended";

const hostServer = createServer();
hostServer.on("stream", (stream, headers) => {
  const chunks = [];
  stream.on("data", (c) => chunks.push(c));
  stream.on("end", () => {
    const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
    let reply = {};
    switch (headers[":path"]) {
      case "/host/v1/durable/step/load":
        reply = steps.has(body.step_name)
          ? { found: true, output: steps.get(body.step_name) }
          : { found: false };
        break;
      case "/host/v1/durable/step/save":
        steps.set(body.step_name, body.output);
        reply = { ok: true };
        break;
      case "/host/v1/durable/wait":
        if (body.kind === "sleep") {
          reply = sleepResolved
            ? { status: "resolved", output: { woke_at: "2026-12-08T00:00:00Z" } }
            : { status: "suspended", wake_at: "2026-12-08T00:00:00Z" };
        } else if (body.kind === "event") {
          if (eventMode === "resolved") reply = { status: "resolved", output: { order_id: "ord-9", ok: true } };
          else if (eventMode === "timed_out") reply = { status: "timed_out" };
          else reply = { status: "suspended" };
        }
        break;
      case "/host/v1/durable/signal":
        reply = { woken: 1 };
        break;
    }
    stream.respond({ ":status": 200, "content-type": "application/json" });
    stream.end(JSON.stringify(reply));
  });
});

hostServer.listen(hostSocket);
await once(hostServer, "listening");

let reserveRuns = 0;
const launch = {
  worker_socket: workerSocket,
  host_socket: hostSocket,
  token,
  identity: {
    abi: 1,
    service: "orders/service/orders",
    contract_revision: "rev-js-wf",
    implementation_revision: "impl-js-wf",
  },
};

const servePromise = serve(launch, JSON.parse, async (_op, _input, ctx) => {
  const res = await ctx.step("reserve", async () => {
    reserveRuns++;
    return { reservation: "r-9" };
  });
  await ctx.sleep("cooldown", 60_000);
  let ev;
  try {
    ev = await ctx.waitForEvent("wait-payment", "payments.settled", {
      matchField: "order_id",
      matchValue: "ord-9",
      timeoutMs: 300_000,
    });
  } catch (err) {
    if (err instanceof WaitTimeoutError) {
      ev = { compensated: true };
    } else {
      throw err;
    }
  }
  const woken = await ctx.signalEvent("audit.done", { ok: true }, "ord-9");
  return { outcome: JSON.stringify({ kind: "result", name: "ok", value: { res, ev, woken } }) };
});

async function invokeOnce() {
  for (let i = 0; i < 50; i++) {
    try {
      const sock = connectUnix(workerSocket);
      await once(sock, "connect");
      const session = connectHTTP2("http://worker", { createConnection: () => sock });
      try {
        const req = session.request({
          ":method": "POST",
          ":path": "/worker/v1/invoke",
          authorization: "Bearer " + token,
          "content-type": "application/json",
        });
        req.end(JSON.stringify({
          service: launch.identity.service,
          operation: "orders/operation/checkout",
          mode: "durable",
          context: {
            invocation_id: "inv-js-1",
            scope: "scope-js-1",
            generation: 1,
            contract_revision: launch.identity.contract_revision,
            execution_id: "exec-js-1",
          },
          input: {},
        }));
        const [headers] = await once(req, "response");
        const chunks = [];
        for await (const chunk of req) chunks.push(chunk);
        return { status: headers[":status"], body: JSON.parse(Buffer.concat(chunks).toString("utf8")) };
      } finally {
        session.destroy();
      }
    } catch {
      await new Promise((r) => setTimeout(r, 15));
    }
  }
  throw new Error("worker did not listen in time");
}

try {
  // Pass 1: reserve runs once, sleep suspends with 202.
  let res = await invokeOnce();
  assert.equal(res.status, 202);
  assert.deepEqual(res.body, { suspended: true });
  assert.equal(reserveRuns, 1);

  // Pass 2: sleep resolved, waitForEvent suspends with 202; reserve replayed from cache.
  sleepResolved = true;
  res = await invokeOnce();
  assert.equal(res.status, 202);
  assert.equal(reserveRuns, 1);

  // Pass 3: timeout triggers WaitTimeoutError compensation path.
  eventMode = "timed_out";
  res = await invokeOnce();
  assert.equal(res.status, 200);
  assert.equal(res.body.outcome.value.ev.compensated, true);
  assert.equal(res.body.outcome.value.woken, 1);
  assert.equal(reserveRuns, 1);

  // Pass 4: resolved event returns decoded payload.
  eventMode = "resolved";
  res = await invokeOnce();
  assert.equal(res.status, 200);
  assert.equal(res.body.outcome.value.ev.order_id, "ord-9");
  assert.equal(res.body.outcome.value.res.reservation, "r-9");
  assert.ok(new SuspendedError() instanceof Error);
} finally {
  process.emit("SIGTERM");
  await servePromise;
  hostServer.close();
  rmSync(dir, { recursive: true, force: true });
}

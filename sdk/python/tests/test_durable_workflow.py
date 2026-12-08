"""Tests for Python SDK durable workflow primitives (step, sleep, wait_for_event, signal_event)."""

from __future__ import annotations

import asyncio
from datetime import timedelta
import json
import os
import tempfile
import unittest

from scenery_sdk import Context, SuspendedError, WaitTimeoutError, serve
from scenery_sdk._h2c import H2Client, H2Server, H2ServerStream


class DurableWorkflowTests(unittest.IsolatedAsyncioTestCase):
    async def test_standalone_step_and_sleep(self) -> None:
        ctx = Context.standalone()
        calls = 0

        def work() -> str:
            nonlocal calls
            calls += 1
            return "ok"

        self.assertEqual(await ctx.step("s1", work), "ok")
        self.assertEqual(calls, 1)
        await ctx.sleep("short", timedelta(milliseconds=1))
        with self.assertRaises(Exception):
            await ctx.wait_for_event("w1", "payments.settled")

    async def test_worker_h2_suspension_and_step_replay(self) -> None:
        with tempfile.TemporaryDirectory(prefix="scenery-py-wf-") as tmpdir:
            host_sock = os.path.join(tmpdir, "host.sock")
            worker_sock = os.path.join(tmpdir, "worker.sock")
            token = "py-sdk-workflow-test-token-at-least-32-chars"

            steps: dict[str, object] = {}
            state = {"sleep_resolved": False, "event_mode": "suspended"}

            async def handle_host(req: H2ServerStream) -> None:
                path = req.headers.get(":path", "")
                raw = await req.body.read_all(1 << 20)
                body = json.loads(raw.decode("utf-8")) if raw else {}
                reply: dict[str, object] = {}
                if path == "/host/v1/durable/step/load":
                    name = body["step_name"]
                    reply = {"found": True, "output": steps[name]} if name in steps else {"found": False}
                elif path == "/host/v1/durable/step/save":
                    steps[body["step_name"]] = body["output"]
                    reply = {"ok": True}
                elif path == "/host/v1/durable/wait":
                    if body["kind"] == "sleep":
                        reply = (
                            {"status": "resolved", "output": {"woke_at": "2026-12-08T00:00:00Z"}}
                            if state["sleep_resolved"]
                            else {"status": "suspended", "wake_at": "2026-12-08T00:00:00Z"}
                        )
                    elif body["kind"] == "event":
                        mode = state["event_mode"]
                        if mode == "resolved":
                            reply = {"status": "resolved", "output": {"order_id": "ord-11", "ok": True}}
                        elif mode == "timed_out":
                            reply = {"status": "timed_out"}
                        else:
                            reply = {"status": "suspended"}
                elif path == "/host/v1/durable/signal":
                    reply = {"woken": 1}
                await req.respond(
                    200,
                    {"content-type": "application/json"},
                    json.dumps(reply).encode("utf-8"),
                )

            host_server = H2Server(host_sock, handle_host)
            await host_server.start()

            launch = {
                "worker_socket": worker_sock,
                "host_socket": host_sock,
                "token": token,
                "identity": {
                    "abi": 1,
                    "service": "orders/service/orders",
                    "contract_revision": "rev-py-wf",
                    "implementation_revision": "impl-py-wf",
                },
            }
            reserve_runs = 0

            async def dispatch(_op: str, _input: object, ctx: Context) -> tuple[str, None]:
                async def do_reserve() -> dict[str, str]:
                    nonlocal reserve_runs
                    reserve_runs += 1
                    return {"reservation": "r-11"}

                res = await ctx.step("reserve", do_reserve)
                await ctx.sleep("cooldown", timedelta(minutes=1))
                try:
                    ev = await ctx.wait_for_event(
                        "wait-payment",
                        "payments.settled",
                        match_field="order_id",
                        match_value="ord-11",
                        timeout=timedelta(minutes=5),
                    )
                except WaitTimeoutError:
                    ev = {"compensated": True}
                woken = await ctx.signal_event("audit.done", {"ok": True}, match_key="ord-11")
                return json.dumps({"kind": "result", "name": "ok", "value": {"res": res, "ev": ev, "woken": woken}}), None

            worker_task = asyncio.create_task(serve(launch, dispatch))
            for _ in range(50):
                if os.path.exists(worker_sock):
                    break
                await asyncio.sleep(0.01)

            client = H2Client(worker_sock)

            async def invoke_once() -> tuple[int, dict[str, object]]:
                payload = json.dumps({
                    "service": launch["identity"]["service"],
                    "operation": "orders/operation/checkout",
                    "mode": "durable",
                    "context": {
                        "invocation_id": "inv-py-1",
                        "scope": "scope-py-1",
                        "generation": 1,
                        "contract_revision": launch["identity"]["contract_revision"],
                        "execution_id": "exec-py-1",
                    },
                    "input": {},
                }).encode("utf-8")
                resp = await client.request(
                    "POST",
                    "/worker/v1/invoke",
                    {"authorization": "Bearer " + token, "content-type": "application/json"},
                    body=payload,
                )
                raw = await resp.body.read_all(1 << 20)
                return resp.status, json.loads(raw.decode("utf-8"))

            try:
                # Pass 1: reserve runs once, sleep suspends with 202.
                status, body = await invoke_once()
                self.assertEqual(status, 202)
                self.assertEqual(body, {"suspended": True})
                self.assertEqual(reserve_runs, 1)

                # Pass 2: sleep resolved, wait_for_event suspends with 202; reserve replayed.
                state["sleep_resolved"] = True
                status, body = await invoke_once()
                self.assertEqual(status, 202)
                self.assertEqual(reserve_runs, 1)

                # Pass 3: timeout triggers WaitTimeoutError compensation path.
                state["event_mode"] = "timed_out"
                status, body = await invoke_once()
                self.assertEqual(status, 200)
                self.assertTrue(body["outcome"]["value"]["ev"]["compensated"])
                self.assertEqual(body["outcome"]["value"]["woken"], 1)
                self.assertEqual(reserve_runs, 1)

                # Pass 4: resolved event returns decoded payload.
                state["event_mode"] = "resolved"
                status, body = await invoke_once()
                self.assertEqual(status, 200)
                self.assertEqual(body["outcome"]["value"]["ev"]["order_id"], "ord-11")
                self.assertEqual(body["outcome"]["value"]["res"]["reservation"], "r-11")
                self.assertIsInstance(SuspendedError(), Exception)
            finally:
                client.close()
                worker_task.cancel()
                try:
                    await worker_task
                except asyncio.CancelledError:
                    pass
                await host_server.drain_and_close()


if __name__ == "__main__":
    unittest.main()

package generate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/compiler"
)

func TestGenerateTypeScriptSyncClientEndToEnd(t *testing.T) {
	root := t.TempDir()
	appSCN := `
workspace {
  managed_generated_roots = ["client/generated"]
}
application "sync_app" {}
http_gateway "public_api" {
  exposure        = "internet"
  base_path       = "/api"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}
module "tasks" {
  source = "./tasks"
  inputs = {
    gateway = http_gateway.public_api
  }
}
typescript_client "public_api" {
  gateways    = [http_gateway.public_api]
  package     = "@example/sync-app"
  module      = "esm"
  runtime     = "fetch"
  output_root = "client/generated"
}
`
	pkgSCN := `
package "tasks" {
  go_contract { import_path = "example.test/sync-app/tasks" }
}
input "gateway" { type = resource_ref("http_gateway") }

service "tasks" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = std.authentication.none
    authorization  = std.authorization.public
    pipeline       = std.pipeline.empty
    auto_bind      = true
  }
  publisher "updated" { event = event.task_updated }
  publisher "created" { event = event.task_created }
}

record "task" {
  field "id" { type = string }
  field "title" { type = string }
  field "done" { type = bool }
  field "updated_at" { type = optional(string) }
}

record "task_list" {
  field "items" { type = list(record.task) }
}

record "summary" {
  field "total" { type = int64 }
}

record "task_id_input" {
  field "id" { type = string }
}

event "task_updated" {
  payload               = record.task
  external_name         = "tasks.updated"
  client_visible        = true
  client_visible_fields = ["id", "title", "done", "updated_at"]
  invalidates_entities  = ["summary"]
  updates "list_patch" {
    operation  = operation.list_tasks
    mode       = "merge_item"
    list_field = "items"
    key        = "id"
  }
  updates "detail_patch" {
    operation = operation.get_task
    mode      = "merge"
    key       = "id"
  }
}

event "task_created" {
  payload        = record.task
  external_name  = "tasks.created"
  client_visible = true
  invalidates    = [operation.list_tasks]
  invalidates_entities = ["summary"]
}

operation "list_tasks" {
  service  = service.tasks
  input    = std.type.unit
  entities = ["tasks"]
  handler { method = "ListTasks" }
  result "ok" { type = record.task_list }
  http {
    method = "GET"
    path   = "/tasks"
  }
}

operation "get_task" {
  service  = service.tasks
  input    = record.task_id_input
  entities = ["tasks"]
  handler { method = "GetTask" }
  result "ok" { type = record.task }
  error "not_found" { type = std.type.problem }
  http {
    method = "GET"
    path   = "/tasks/{id}"
    response "ok" {
      when   = result.ok
      status = 200
      body {
        codec = "json"
        from  = result.ok
      }
    }
    response "not_found" {
      when   = error.not_found
      status = 404
      body {
        codec = "problem_json"
        from  = error.not_found
      }
    }
  }
}

operation "get_summary" {
  service  = service.tasks
  input    = std.type.unit
  entities = ["summary"]
  handler { method = "GetSummary" }
  result "ok" { type = record.summary }
  http {
    method = "GET"
    path   = "/summary"
  }
}

operation "create_task" {
  service              = service.tasks
  invalidates_entities = ["summary"]
  handler { method = "CreateTask" }
  input {
    field "title" { type = string }
  }
  result "created" { type = record.task }
  error "invalid" { type = std.type.problem }
  updates "prepend_list" {
    operation  = operation.list_tasks
    mode       = "upsert_item"
    list_field = "items"
    key        = "id"
  }
  http {
    method = "POST"
    path   = "/tasks"
    response "created" {
      when   = result.created
      status = 200
      body {
        codec = "json"
        from  = result.created
      }
    }
    response "invalid" {
      when   = error.invalid
      status = 422
      body {
        codec = "problem_json"
        from  = error.invalid
      }
    }
  }
}

operation "delete_task" {
  service              = service.tasks
  input                = record.task_id_input
  invalidates_entities = ["summary"]
  handler { method = "DeleteTask" }
  result "deleted" { type = std.type.unit }
  updates "remove_from_list" {
    operation  = operation.list_tasks
    mode       = "remove_item"
    list_field = "items"
    key        = "id"
  }
  http {
    method = "DELETE"
    path   = "/tasks/{id}"
  }
}

export "list_tasks" { value = operation.list_tasks }
export "get_task" { value = operation.get_task }
export "get_summary" { value = operation.get_summary }
export "create_task" { value = operation.create_task }
export "delete_task" { value = operation.delete_task }
`
	if err := os.WriteFile(filepath.Join(root, "app.scn"), []byte(appSCN), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tasks", "package.scn"), []byte(pkgSCN), 0o644); err != nil {
		t.Fatal(err)
	}

	compiled, err := compiler.Compile(root)
	if err != nil || !compiled.Valid() {
		t.Fatalf("compile failed: err=%v diags=%+v", err, diagnosticsOf(compiled))
	}

	if _, err := GenerateTypeScriptClientsFromResult(compiled, "public_api", false); err != nil {
		t.Fatalf("GenerateTypeScriptClientsFromResult: %v", err)
	}

	genDir := filepath.Join(root, "client", "generated")
	syncBytes, err := os.ReadFile(filepath.Join(genDir, "sync.ts"))
	if err != nil {
		t.Fatalf("read sync.ts: %v", err)
	}
	syncSource := string(syncBytes)
	if strings.Contains(strings.ToLower(syncSource), "scenery") {
		t.Fatal("generated sync.ts must remain brand-neutral")
	}

	for _, want := range []string{
		`export class PublicApiSyncClient`,
		`export function createSyncClient(`,
		`export function createReactHooks<E>(`,
		`"operationEntities":`,
		`"entityOperations":`,
		`"mutationInvalidates":`,
		`"eventInvalidates":`,
		`"mutationUpdates":`,
		`"eventUpdates":`,
		`"updated_at": "updatedAt"`,
		`"tasks.updated"`,
		`"tasks.created"`,
		`"mode": "merge_item"`,
		`"mode": "upsert_item"`,
		`"mode": "remove_item"`,
	} {
		if !strings.Contains(syncSource, want) {
			t.Fatalf("sync.ts missing %q:\n%s", want, syncSource)
		}
	}

	bunPath, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun not available; skipping TypeScript sync runtime verification")
	}

	testScript := `
import { describe, expect, test } from "bun:test";
import { createSyncClient, createReactHooks, url, type LiveFetch } from "./generated/index.ts";

function sseStream(chunks: string[], closeAfter = true): ReadableStream<Uint8Array> {
  const encoder = new TextEncoder();
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(encoder.encode(chunk));
      }
      if (closeAfter) controller.close();
    },
  });
}

function flushMicrotasks(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 25));
}

describe("generated reactive SyncClient", () => {
  test("deduplicates concurrent queries, applies declarative mutation updates/invalidations, and rolls back optimistic errors", async () => {
    let tasksFetches = 0;
    let summaryFetches = 0;
    let tasks = [{ id: "t1", title: "Initial", done: false }];
    let total = 1;
    let failNextCreate = false;

    const fakeFetch: LiveFetch = async (input, init) => {
      const reqUrl = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? "GET";
      if (reqUrl.includes("/_live/")) {
        return new Response(sseStream([": connected\n\n"], false), { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (reqUrl.endsWith("/tasks") && method === "GET") {
        tasksFetches += 1;
        return new Response(JSON.stringify({ items: tasks }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (reqUrl.endsWith("/summary") && method === "GET") {
        summaryFetches += 1;
        return new Response(JSON.stringify({ total: String(total) }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (reqUrl.endsWith("/tasks") && method === "POST") {
        if (failNextCreate) {
          failNextCreate = false;
          return new Response(JSON.stringify({ code: "invalid", message: "bad title" }), {
            status: 422,
            headers: { "Content-Type": "application/problem+json" },
          });
        }
        const body = JSON.parse(String(init?.body ?? "{}"));
        const created = { id: "t2", title: body.title, done: false };
        tasks = [created, ...tasks];
        total += 1;
        return new Response(JSON.stringify(created), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (reqUrl.includes("/tasks/") && method === "DELETE") {
        const id = reqUrl.split("/").pop()!;
        tasks = tasks.filter((t) => t.id !== id);
        total -= 1;
        return new Response(null, { status: 204 });
      }
      return new Response("not found", { status: 404 });
    };

    const sync = createSyncClient({
      baseUrl: url("https://app.example.test/api"),
      fetch: fakeFetch as typeof globalThis.fetch,
      liveEnabled: false,
    });

    // Two concurrent subscribers should trigger only ONE fetch.
    let listNotifications = 0;
    const unsub1 = sync.subscribeQuery("listTasks", {}, () => { listNotifications += 1; });
    const unsub2 = sync.subscribeQuery("listTasks", {}, () => {});
    const unsubSummary = sync.subscribeQuery("getSummary", {}, () => {});
    await flushMicrotasks();

    expect(tasksFetches).toBe(1);
    expect(summaryFetches).toBe(1);
    expect(sync.getQueryData("listTasks", {})?.items.length).toBe(1);
    expect(sync.getQueryData("getSummary", {})?.total).toBe(1n);

    // Declarative mutation upsert_item updates listTasks in-place (no extra listTasks fetch)
    // and invalidates_entities=["summary"] automatically refetches getSummary!
    await sync.mutate("createTask", { title: "Ship sync" });
    await flushMicrotasks();

    expect(tasksFetches).toBe(1);
    expect(summaryFetches).toBe(2);
    expect(sync.getQueryData("listTasks", {})?.items.map((x) => x.id)).toEqual(["t2", "t1"]);
    expect(sync.getQueryData("getSummary", {})?.total).toBe(2n);
    expect(listNotifications).toBeGreaterThan(0);

    // Optimistic update rolls back cleanly when mutation returns an error outcome.
    failNextCreate = true;
    const badOutcome = await sync.mutate("createTask", { title: "Will fail" }, {
      optimisticUpdate: (cache) => {
        cache.updateQueryData("listTasks", {}, (cur) =>
          cur ? { items: [{ id: "opt", title: "Will fail", done: false }, ...cur.items] } : cur,
        );
      },
    });
    expect(badOutcome.kind).not.toBe("result");
    expect(sync.getQueryData("listTasks", {})?.items.map((x) => x.id)).toEqual(["t2", "t1"]);

    // Declarative remove_item uses mutation input key ("id") even when result is Unit (204).
    await sync.mutate("deleteTask", { id: "t2" });
    await flushMicrotasks();
    expect(sync.getQueryData("listTasks", {})?.items.map((x) => x.id)).toEqual(["t1"]);
    expect(summaryFetches).toBe(3);

    unsub1();
    unsub2();
    unsubSummary();
    sync.dispose();
  });

  test("applies live SSE events (wire->camelCase patch + entity invalidation), reconnect catchup, and durable job tracking", async () => {
    let listFetches = 0;
    let summaryFetches = 0;
    let liveAttempts = 0;
    let liveController: ReadableStreamDefaultController<Uint8Array> | null = null;
    const encoder = new TextEncoder();

    const fakeFetch: LiveFetch = async (input) => {
      const reqUrl = typeof input === "string" ? input : input instanceof URL ? input.toString() : input.url;
      if (reqUrl.includes("/_live/events")) {
        liveAttempts += 1;
        const stream = new ReadableStream<Uint8Array>({
          start(controller) {
            liveController = controller;
            controller.enqueue(encoder.encode(": connected\n\n"));
          },
        });
        return new Response(stream, { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      if (reqUrl.includes("/_live/jobs/exec-42")) {
        return new Response(
          sseStream([
            'event: progress\ndata: {"execution_id":"exec-42","service":"tasks","state":"running","stage":"parse","progress":0.5}\n\n',
            'event: progress\ndata: {"execution_id":"exec-42","service":"tasks","state":"succeeded","stage":"done","progress":1.0}\n\n',
          ]),
          { status: 200, headers: { "Content-Type": "text/event-stream" } },
        );
      }
      if (reqUrl.endsWith("/tasks")) {
        listFetches += 1;
        return new Response(JSON.stringify({ items: [{ id: "t1", title: "Original", done: false }] }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (reqUrl.endsWith("/tasks/t1")) {
        return new Response(JSON.stringify({ id: "t1", title: "Original", done: false }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      if (reqUrl.endsWith("/summary")) {
        summaryFetches += 1;
        return new Response(JSON.stringify({ total: String(summaryFetches) }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response("not found", { status: 404 });
    };

    const sync = createSyncClient({
      baseUrl: url("https://app.example.test/api"),
      fetch: fakeFetch as typeof globalThis.fetch,
      live: { reconnectDelayMs: 100 },
    });

    const unsubList = sync.subscribeQuery("listTasks", {}, () => {});
    const unsubDetail = sync.subscribeQuery("getTask", { id: "t1" }, () => {});
    const unsubSummary = sync.subscribeQuery("getSummary", {}, () => {});
    await flushMicrotasks();

    expect(liveAttempts).toBe(1);
    expect(sync.connectionState).toBe("connected");
    expect(listFetches).toBe(1);
    expect(summaryFetches).toBe(1);

    // Push live tenant event with snake_case wire field updated_at.
    liveController!.enqueue(
      encoder.encode(
        'event: tasks.updated\ndata: {"event_id":"e1","event":"tasks.updated","payload":{"id":"t1","title":"Live Patched","done":true,"updated_at":"2026-12-07T22:00:00Z"}}\n\n',
      ),
    );
    await flushMicrotasks();

    // Both listTasks (merge_item) and getTask (merge) patched in-place with camelCase updatedAt, zero list refetch!
    expect(listFetches).toBe(1);
    expect(sync.getQueryData("listTasks", {})?.items[0]).toEqual({
      id: "t1",
      title: "Live Patched",
      done: true,
      updatedAt: "2026-12-07T22:00:00Z",
    });
    expect(sync.getQueryData("getTask", { id: "t1" })?.title).toBe("Live Patched");
    expect(sync.getQueryData("getTask", { id: "t1" })?.updatedAt).toBe("2026-12-07T22:00:00Z");
    // Entity "summary" was invalidated by tasks.updated -> refetched automatically!
    expect(summaryFetches).toBe(2);

    // Simulate network drop / laptop sleep -> SSE closes -> reconnects -> triggers catchup refetch!
    liveController!.close();
    await new Promise((r) => setTimeout(r, 220));
    expect(liveAttempts).toBeGreaterThanOrEqual(2);
    expect(listFetches).toBeGreaterThanOrEqual(2);

    // Durable job tracking via subscribeJob: streams progress -> terminal -> invalidates entities on complete!
    const summaryBeforeJob = summaryFetches;
    let sawTerminal = false;
    const unsubJob = sync.subscribeJob("exec-42", () => {}, {
      invalidateEntitiesOnComplete: ["summary"],
      onTerminal: (ev) => {
        if (ev.state === "succeeded") sawTerminal = true;
      },
    });
    await flushMicrotasks();
    expect(sawTerminal).toBe(true);
    expect(sync.getJobState("exec-42").status).toBe("succeeded");
    expect(sync.getJobState("exec-42").progress).toBe(1);
    expect(sync.getJobState("exec-42").isTerminal).toBe(true);
    expect(summaryFetches).toBe(summaryBeforeJob + 1);

    // Verify createReactHooks factory exports all expected hooks.
    const hooks = createReactHooks({
      createContext: () => ({ Provider: () => null }),
      useContext: () => sync,
      useSyncExternalStore: (_sub, get) => get(),
      useCallback: (fn) => fn,
      useEffect: () => {},
      useState: (init) => [typeof init === "function" ? (init as () => unknown)() : init, () => {}],
      useRef: (init) => ({ current: init }),
      createElement: () => null,
    });
    expect(typeof hooks.SyncProvider).toBe("function");
    expect(typeof hooks.useQuery).toBe("function");
    expect(typeof hooks.useMutation).toBe("function");
    expect(typeof hooks.useDurableJob).toBe("function");
    expect(typeof hooks.useLiveEvent).toBe("function");
    expect(typeof hooks.useLiveConnectionState).toBe("function");

    unsubJob();
    unsubList();
    unsubDetail();
    unsubSummary();
    sync.dispose();
  });
});
`
	testFile := filepath.Join(root, "client", "sync.test.ts")
	if err := os.WriteFile(testFile, []byte(testScript), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bunPath, "test", testFile)
	cmd.Dir = filepath.Join(root, "client")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun test failed: %v\n%s", err, string(output))
	}
}

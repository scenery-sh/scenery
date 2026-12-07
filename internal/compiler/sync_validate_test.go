package compiler

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestValidateSyncContracts(t *testing.T) {
	itemRecord := Resource{
		Module:  "links",
		Kind:    "scenery.record",
		Name:    "link_item",
		Address: "links/record/link_item",
		Spec: map[string]any{
			"field": []any{
				map[string]any{"name": "slug", "type": map[string]any{"$ref": "string"}},
				map[string]any{"name": "title", "type": map[string]any{"$ref": "optional(string)"}},
			},
		},
	}
	listResult := Resource{
		Module:  "links",
		Kind:    "scenery.record",
		Name:    "list_links_result",
		Address: "links/record/list_links_result",
		Spec: map[string]any{
			"field": []any{
				map[string]any{"name": "items", "type": map[string]any{"$expression": "list(record.link_item)"}},
				map[string]any{"name": "total", "type": map[string]any{"$ref": "int64"}},
			},
		},
	}
	slugInput := Resource{
		Module:  "links",
		Kind:    "scenery.record",
		Name:    "slug_input",
		Address: "links/record/slug_input",
		Spec: map[string]any{
			"field": []any{
				map[string]any{"name": "slug", "type": map[string]any{"$ref": "string"}},
			},
		},
	}
	eventPayload := Resource{
		Module:  "links",
		Kind:    "scenery.record",
		Name:    "link_enriched_payload",
		Address: "links/record/link_enriched_payload",
		Spec: map[string]any{
			"field": []any{
				map[string]any{"name": "slug", "type": map[string]any{"$ref": "string"}},
				map[string]any{"name": "title", "type": map[string]any{"$ref": "string"}},
				map[string]any{"name": "internal_score", "type": map[string]any{"$ref": "int64"}},
			},
		},
	}
	listOp := Resource{
		Module:  "links",
		Kind:    "scenery.operation",
		Name:    "list_links",
		Address: "links/operation/list_links",
		Spec: map[string]any{
			"input":    map[string]any{"$ref": "std.type.unit"},
			"entities": []any{"links"},
			"result": []any{
				map[string]any{"name": "ok", "type": map[string]any{"$ref": "record.list_links_result"}},
			},
		},
	}
	getOp := Resource{
		Module:  "links",
		Kind:    "scenery.operation",
		Name:    "get_link",
		Address: "links/operation/get_link",
		Spec: map[string]any{
			"input":    map[string]any{"$ref": "record.slug_input"},
			"entities": []any{"links"},
			"result": []any{
				map[string]any{"name": "ok", "type": map[string]any{"$ref": "record.link_item"}},
			},
		},
	}

	baseResources := []Resource{itemRecord, listResult, slugInput, eventPayload, listOp, getOp}

	run := func(extra ...Resource) []string {
		all := append(append([]Resource(nil), baseResources...), extra...)
		byAddr := map[string]Resource{}
		for _, r := range all {
			byAddr[r.Address] = r
		}
		diags := validateSyncContracts(all, byAddr)
		var codes []string
		for _, d := range diags {
			codes = append(codes, d.Code)
		}
		return codes
	}

	t.Run("valid mutation and event sync contracts", func(t *testing.T) {
		deleteOp := Resource{
			Module:  "links",
			Kind:    "scenery.operation",
			Name:    "delete_link",
			Address: "links/operation/delete_link",
			Spec: map[string]any{
				"input":                map[string]any{"$ref": "record.slug_input"},
				"invalidates":          []any{map[string]any{"$ref": "operation.get_link"}},
				"invalidates_entities": []any{"stats"},
				"result":               []any{map[string]any{"name": "deleted", "type": map[string]any{"$ref": "std.type.unit"}}},
				"updates": []any{
					map[string]any{
						"name":       "remove_from_list",
						"operation":  map[string]any{"$ref": "operation.list_links"},
						"mode":       "remove_item",
						"list_field": "items",
						"key":        "slug",
					},
				},
			},
		}
		enrichedEvent := Resource{
			Module:  "links",
			Kind:    "scenery.event",
			Name:    "link_enriched",
			Address: "links/event/link_enriched",
			Spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.link_enriched_payload"},
				"external_name":         "links.enriched",
				"client_visible":        true,
				"client_visible_fields": []any{"slug", "title"},
				"invalidates_entities":  []any{"stats"},
				"updates": []any{
					map[string]any{
						"name":       "patch_list",
						"operation":  map[string]any{"$ref": "operation.list_links"},
						"mode":       "merge_item",
						"list_field": "items",
						"key":        "slug",
					},
					map[string]any{
						"name":      "patch_detail",
						"operation": map[string]any{"$ref": "operation.get_link"},
						"mode":      "merge",
						"key":       "slug",
					},
				},
			},
		}
		if got := run(deleteOp, enrichedEvent); len(got) != 0 {
			t.Fatalf("unexpected diagnostics: %v", got)
		}
	})

	t.Run("event sync requires client_visible true", func(t *testing.T) {
		ev := Resource{
			Module:  "links",
			Kind:    "scenery.event",
			Name:    "hidden",
			Address: "links/event/hidden",
			Spec: map[string]any{
				"payload":              map[string]any{"$ref": "record.link_enriched_payload"},
				"client_visible":       false,
				"invalidates_entities": []any{"links"},
			},
		}
		if got := run(ev); !slices.Equal(got, []string{"SCN2317"}) {
			t.Fatalf("got %v, want [SCN2317]", got)
		}
	})

	t.Run("event updates key must be in client_visible_fields", func(t *testing.T) {
		ev := Resource{
			Module:  "links",
			Kind:    "scenery.event",
			Name:    "bad_key",
			Address: "links/event/bad_key",
			Spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.link_enriched_payload"},
				"client_visible":        true,
				"client_visible_fields": []any{"title"},
				"updates": []any{
					map[string]any{
						"name":       "patch_list",
						"operation":  map[string]any{"$ref": "operation.list_links"},
						"mode":       "merge_item",
						"list_field": "items",
						"key":        "slug",
					},
				},
			},
		}
		if got := run(ev); !slices.Equal(got, []string{"SCN2317"}) {
			t.Fatalf("got %v, want [SCN2317]", got)
		}
	})

	t.Run("operation rejects self invalidation and non-list list_field", func(t *testing.T) {
		op := Resource{
			Module:  "links",
			Kind:    "scenery.operation",
			Name:    "bad_op",
			Address: "links/operation/bad_op",
			Spec: map[string]any{
				"input":       map[string]any{"$ref": "record.slug_input"},
				"invalidates": []any{map[string]any{"$ref": "operation.bad_op"}},
				"updates": []any{
					map[string]any{
						"name":       "bad_list_field",
						"operation":  map[string]any{"$ref": "operation.list_links"},
						"mode":       "remove_item",
						"list_field": "total",
						"key":        "slug",
					},
				},
			},
		}
		if got := run(op); !slices.Equal(got, []string{"SCN2318", "SCN2318"}) {
			t.Fatalf("got %v, want [SCN2318 SCN2318]", got)
		}
	})

	t.Run("operation rejects missing key on list mode and missing source field", func(t *testing.T) {
		op := Resource{
			Module:  "links",
			Kind:    "scenery.operation",
			Name:    "bad_keys",
			Address: "links/operation/bad_keys",
			Spec: map[string]any{
				"input": map[string]any{"$ref": "record.slug_input"},
				"updates": []any{
					map[string]any{
						"name":      "missing_key",
						"operation": map[string]any{"$ref": "operation.list_links"},
						"mode":      "upsert_item",
					},
					map[string]any{
						"name":      "unknown_source",
						"operation": map[string]any{"$ref": "operation.get_link"},
						"mode":      "merge",
						"key":       "slug=nonexistent",
					},
				},
			},
		}
		if got := run(op); !slices.Equal(got, []string{"SCN2318", "SCN2318"}) {
			t.Fatalf("got %v, want [SCN2318 SCN2318]", got)
		}
	})
}

func TestCompileSyncContractInSCNSource(t *testing.T) {
	root := t.TempDir()
	appSCN := `
workspace {
  managed_generated_roots = ["client/generated"]
}
application "sync_demo" {}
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
  package     = "@example/sync-demo"
  module      = "esm"
  runtime     = "fetch"
  output_root = "client/generated"
}
`
	pkgSCN := `
package "tasks" {
  go_contract { import_path = "example.test/sync-demo/tasks" }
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
}

record "task" {
  field "id" { type = string }
  field "title" { type = string }
  field "done" { type = bool }
}

record "task_list" {
  field "items" { type = list(record.task) }
}

event "task_updated" {
  payload               = record.task
  external_name         = "tasks.updated"
  client_visible        = true
  client_visible_fields = ["id", "title", "done"]
  invalidates_entities  = ["summary"]
  updates "list_patch" {
    operation  = operation.list_tasks
    mode       = "merge_item"
    list_field = "items"
    key        = "id"
  }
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

operation "create_task" {
  service              = service.tasks
  invalidates          = [operation.list_tasks]
  invalidates_entities = ["summary"]
  handler { method = "CreateTask" }
  input {
    field "title" { type = string }
  }
  result "created" { type = record.task }
  updates "prepend_task" {
    operation  = operation.list_tasks
    mode       = "upsert_item"
    list_field = "items"
    key        = "id"
  }
  http {
    method = "POST"
    path   = "/tasks"
  }
}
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
	res, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile error: %v", err)
	}
	if !res.Valid() {
		t.Fatalf("expected valid compilation, got diagnostics: %+v", res.Diagnostics)
	}
}

package compiler

import (
	"testing"
)

func TestHTTPAutoBindingPathQueryAndBody(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "items" {
  go_contract {
    import_path = "example.test/demo/solar/items"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "authentication" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.authentication
    authorization  = var.authorization
    pipeline       = var.http_pipeline
    auto_bind      = true
  }
}

record "list_input" {
  field "tenant_id" { type = string }
  field "limit" { type = optional(int32) }
  field "page_size" {
    type      = optional(int32)
    wire_name = "pageSize"
  }
  field "tags" { type = optional(list(string)) }
}

record "create_input" {
  field "tenant_id" { type = string }
  field "name" { type = string }
  field "note" { type = optional(string) }
}

record "standalone_create_input" {
  field "name" { type = string }
}

record "archive_input" {
  field "tenant_id" { type = string }
  field "id" { type = string }
}

record "upload_input" {
  field "tenant_id" { type = string }
  field "payload" { type = bytes }
}

record "tail_input" {
  field "tenant_id" { type = string }
  field "rel_path" { type = relative_path }
}

record "item" {
  field "id" { type = string }
}

operation "list_items" {
  input = record.list_input
  handler { method = "ListItems" }
  result "success" { type = record.item }
  http {
    method = "GET"
    path   = "/tenants/{tenant_id}/items"
  }
}

operation "create_item" {
  input = record.create_input
  handler { method = "CreateItem" }
  result "success" { type = record.item }
  http {
    method = "POST"
    path   = "/tenants/{tenant_id}/items"
  }
}

operation "create_standalone" {
  input = record.standalone_create_input
  handler { method = "CreateStandalone" }
  result "success" { type = record.item }
  http {
    method = "POST"
    path   = "/items"
  }
}

operation "archive_item" {
  input = record.archive_input
  handler { method = "ArchiveItem" }
  result "success" { type = std.type.unit }
  http {
    method = "POST"
    path   = "/tenants/{tenant_id}/items/{id}/archive"
  }
}

operation "upload_blob" {
  input = record.upload_input
  handler { method = "UploadBlob" }
  result "success" { type = std.type.unit }
  http {
    method = "POST"
    path   = "/tenants/{tenant_id}/blob"
    body {
      codec = "bytes"
      to    = operation.upload_blob.input.payload
    }
  }
}

operation "read_tail" {
  input = record.tail_input
  handler { method = "ReadTail" }
  result "success" { type = record.item }
  http {
    method = "GET"
    path   = "/tenants/{tenant_id}/files/{rel_path...}"
  }
}
`
	root := writeHTTPShorthandFixture(t, pkgSCN)
	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !result.Valid() {
		t.Fatalf("expected valid contract, got diagnostics: %+v", result.Diagnostics)
	}

	byAddr := map[string]Resource{}
	for _, r := range result.Manifest.Resources {
		byAddr[r.Address] = r
	}

	// 1. GET with auto path_parameter + auto query_parameters (including wire_name).
	listHTTP := byAddr["items/binding/list_items_http"].Spec["http"].(map[string]any)
	if got := namedChildren(listHTTP, "path_parameter"); len(got) != 1 || stringValue(got[0]["name"]) != "tenant_id" {
		t.Fatalf("list_items path_parameter = %+v", got)
	}
	queries := namedChildren(listHTTP, "query_parameter")
	if len(queries) != 3 {
		t.Fatalf("list_items query_parameter count = %d, want 3: %+v", len(queries), queries)
	}
	qNames := map[string]string{}
	for _, q := range queries {
		qNames[stringValue(q["name"])] = refOrString(q["to"])
	}
	if qNames["limit"] != "operation.list_items.input.limit" ||
		qNames["pageSize"] != "operation.list_items.input.page_size" ||
		qNames["tags"] != "operation.list_items.input.tags" {
		t.Fatalf("unexpected query bindings: %+v", qNames)
	}
	if listHTTP["body"] != nil {
		t.Fatalf("GET binding should not synthesize body: %+v", listHTTP["body"])
	}

	// 2. POST with path + remaining fields -> auto path_parameter + auto JSON body with include.
	createHTTP := byAddr["items/binding/create_item_http"].Spec["http"].(map[string]any)
	if got := namedChildren(createHTTP, "path_parameter"); len(got) != 1 || stringValue(got[0]["name"]) != "tenant_id" {
		t.Fatalf("create_item path_parameter = %+v", got)
	}
	body, ok := createHTTP["body"].(map[string]any)
	if !ok || stringValue(body["codec"]) != "json" || refOrString(body["to"]) != "operation.create_item.input" {
		t.Fatalf("create_item body = %+v", createHTTP["body"])
	}
	include, _ := body["include"].([]any)
	if len(include) != 2 || refOrString(include[0]) != "operation.create_item.input.name" || refOrString(include[1]) != "operation.create_item.input.note" {
		t.Fatalf("create_item body.include = %+v", include)
	}
	// Auto JSON body should also receive standard 413/415 responses.
	var has413, has415 bool
	for _, resp := range namedChildren(createHTTP, "response") {
		switch stringValue(resp["status"]) {
		case "413":
			has413 = true
		case "415":
			has415 = true
		}
	}
	if !has413 || !has415 {
		t.Fatalf("expected standard 413/415 responses for auto body, got has413=%v has415=%v", has413, has415)
	}

	// 3. POST with no path params -> whole-record JSON body without include.
	standaloneBody := byAddr["items/binding/create_standalone_http"].Spec["http"].(map[string]any)["body"].(map[string]any)
	if standaloneBody["include"] != nil || refOrString(standaloneBody["to"]) != "operation.create_standalone.input" {
		t.Fatalf("standalone body = %+v", standaloneBody)
	}

	// 4. POST with all fields in path -> no synthetic body.
	archiveHTTP := byAddr["items/binding/archive_item_http"].Spec["http"].(map[string]any)
	if len(namedChildren(archiveHTTP, "path_parameter")) != 2 || archiveHTTP["body"] != nil {
		t.Fatalf("archive_item should have 2 path params and no body: %+v", archiveHTTP)
	}

	// 5. Explicit bytes body preserved while {tenant_id} still auto-binds.
	uploadHTTP := byAddr["items/binding/upload_blob_http"].Spec["http"].(map[string]any)
	if len(namedChildren(uploadHTTP, "path_parameter")) != 1 {
		t.Fatalf("upload_blob path_parameter = %+v", uploadHTTP["path_parameter"])
	}
	if stringValue(uploadHTTP["body"].(map[string]any)["codec"]) != "bytes" {
		t.Fatalf("upload_blob explicit body overwritten: %+v", uploadHTTP["body"])
	}

	// 6. Auto path_tail receives effective defaults.
	tailHTTP := byAddr["items/binding/read_tail_http"].Spec["http"].(map[string]any)
	tails := namedChildren(tailHTTP, "path_tail")
	if len(tails) != 1 || stringValue(tails[0]["target_type"]) != "relative_path" {
		t.Fatalf("read_tail path_tail = %+v", tails)
	}
}

func TestHTTPAutoBindingOptInPreservesExistingRoutes(t *testing.T) {
	t.Parallel()
	pkgSCN := `
package "items" {
  go_contract {
    import_path = "example.test/demo/solar/items"
  }
}

input "gateway" { type = resource_ref("http_gateway") }
input "authentication" { type = resource_ref("authentication") }
input "authorization" { type = resource_ref("authorization") }
input "http_pipeline" { type = resource_ref("pipeline") }

service "items" {
  runtime = "go"
  implementation { constructor = "NewService" }
  http_defaults {
    gateway        = var.gateway
    authentication = var.authentication
    authorization  = var.authorization
    pipeline       = var.http_pipeline
  }
}

record "action_input" {
  field "id" { type = string }
  field "internal_opt" { type = optional(string) }
}

record "item" {
  field "id" { type = string }
}

operation "legacy_post" {
  input = record.action_input
  handler { method = "LegacyPost" }
  result "success" { type = record.item }
  http {
    method = "POST"
    path   = "/items/{id}/trigger"
    path_parameter "id" { to = operation.legacy_post.input.id }
  }
}

operation "legacy_get" {
  input = record.action_input
  handler { method = "LegacyGet" }
  result "success" { type = record.item }
  http {
    method = "GET"
    path   = "/items/{id}"
    path_parameter "id" { to = operation.legacy_get.input.id }
  }
}

operation "opt_in_post" {
  input = record.action_input
  handler { method = "OptInPost" }
  result "success" { type = record.item }
  http {
    method    = "POST"
    path      = "/items/{id}/opt-in"
    auto_bind = true
  }
}
`
	root := writeHTTPShorthandFixture(t, pkgSCN)
	result, err := Compile(root)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if !result.Valid() {
		t.Fatalf("expected valid contract, got diagnostics: %+v", result.Diagnostics)
	}
	byAddr := map[string]Resource{}
	for _, r := range result.Manifest.Resources {
		byAddr[r.Address] = r
	}
	if body := byAddr["items/binding/legacy_post_http"].Spec["http"].(map[string]any)["body"]; body != nil {
		t.Fatalf("legacy POST without auto_bind must not synthesize body: %+v", body)
	}
	if q := namedChildren(byAddr["items/binding/legacy_get_http"].Spec["http"].(map[string]any), "query_parameter"); len(q) != 0 {
		t.Fatalf("legacy GET without auto_bind must not expose unmapped optional fields: %+v", q)
	}
	if body := byAddr["items/binding/opt_in_post_http"].Spec["http"].(map[string]any)["body"]; body == nil {
		t.Fatal("opt-in POST with auto_bind = true should synthesize body")
	}
}

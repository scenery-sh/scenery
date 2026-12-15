package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"scenery.sh/internal/app"
	"scenery.sh/internal/build"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/generate"
)

const checkCacheMembershipApp = `application "membership" {}
workspace {
  implementation_root "application" {
    path             = "."
    revision_include = ["**/*.go", "go.mod", "go.sum"]
    revision_exclude = ["vendor/**"]
  }
  implementation_root "plugins" {
    path             = "plugins"
    revision_include = ["**/*.go"]
  }
}
module "alpha" {
  source = "./alpha"
}
`

const checkCacheMembershipPackage = `package "alpha" {}
record "ping_out" {
  field "ok" {
    type = bool
  }
}
`

func writeCheckCacheTree(t testing.TB, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// newMembershipCheckCache writes a workspace with Go implementation files and
// JS build output, records a passing check, and returns the pinned version.
func newMembershipCheckCache(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	writeCheckCacheTree(t, root, map[string]string{
		"app.scn":                       checkCacheMembershipApp,
		"alpha/package.scn":             checkCacheMembershipPackage,
		"svc/api/handler.go":            "package api\n",
		"svc/api/handler_test.go":       "package api\n",
		"web/dist/assets/index-a1.js":   "a1",
		"web/dist/assets/vendor-b2.js":  "b2",
		"web/node_modules/pkg/index.go": "package pkg\n",
		"vendor/lib/lib.go":             "package lib\n",
		"plugins/README.md":             "no Go yet",
	})
	var out bytes.Buffer
	if err := runContractCheck(&out, []string{"--app-root", root, "-o", "json"}); err != nil {
		t.Fatalf("initial check failed: %v\n%s", err, out.String())
	}
	pinned, err := app.ReadFrameworkVersion(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, reason := tryCheckCacheHitDetailed(root, pinned); !ok {
		t.Fatalf("fresh cache missed: %s", reason)
	}
	return root, pinned
}

func TestCheckCacheMembershipInvalidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, root string)
		want   string
	}{
		{"unchanged", func(*testing.T, string) {}, checkCacheHit},
		{"js build output churn", func(t *testing.T, root string) {
			must(t, os.Rename(filepath.Join(root, "web/dist/assets/index-a1.js"), filepath.Join(root, "web/dist/assets/index-c3.js")))
			must(t, os.Remove(filepath.Join(root, "web/dist/assets/vendor-b2.js")))
			writeCheckCacheTree(t, root, map[string]string{"web/dist/chunks/new/x.js": "x", "README.md": "doc"})
		}, checkCacheHit},
		{"skipped and excluded dirs", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"web/node_modules/other/x.go": "package x\n", "vendor/new/n.go": "package n\n", ".git/x.go": "x"})
		}, checkCacheHit},
		{"empty new dirs", func(t *testing.T, root string) {
			must(t, os.MkdirAll(filepath.Join(root, "plugins/a/b"), 0o755))
		}, checkCacheHit},
		{"new go file in new nested folder", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"svc/new/deep/x.go": "package deep\n"})
		}, checkCacheMissMembership},
		{"new go file in empty root", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"plugins/p.go": "package p\n"})
		}, checkCacheMissMembership},
		{"implementation root removed", func(t *testing.T, root string) {
			must(t, os.RemoveAll(filepath.Join(root, "plugins")))
		}, checkCacheMissWorkspaceUnstable},
		{"go.mod appears", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"go.mod": "module example.test/m\n"})
		}, checkCacheMissMembership},
		{"go file removed", func(t *testing.T, root string) {
			must(t, os.Remove(filepath.Join(root, "svc/api/handler_test.go")))
		}, checkCacheMissMembership + "|" + checkCacheMissFileChanged},
		{"go file renamed", func(t *testing.T, root string) {
			must(t, os.Rename(filepath.Join(root, "svc/api/handler_test.go"), filepath.Join(root, "svc/api/other_test.go")))
		}, checkCacheMissMembership + "|" + checkCacheMissFileChanged},
		{"go file becomes directory", func(t *testing.T, root string) {
			must(t, os.Remove(filepath.Join(root, "svc/api/handler_test.go")))
			writeCheckCacheTree(t, root, map[string]string{"svc/api/handler_test.go/x.txt": "x"})
		}, checkCacheMissMembership + "|" + checkCacheMissFileChanged},
		{"selected symlink", func(t *testing.T, root string) {
			must(t, os.Symlink("handler.go", filepath.Join(root, "svc/api/link.go")))
		}, checkCacheMissWorkspaceUnstable},
		{"implementation edit", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"svc/api/handler.go": "package api\n\nfunc X() {}\n"})
		}, checkCacheMissFileChanged},
		{"contract edit", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"alpha/package.scn": checkCacheMembershipPackage + "\n"})
		}, checkCacheMissFileChanged},
		{"new contract source", func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"alpha/extra.scn": "record \"extra\" {}\n"})
		}, checkCacheMissSourceDirs},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, pinned := newMembershipCheckCache(t)
			tc.mutate(t, root)
			_, ok, reason := tryCheckCacheHitDetailed(root, pinned)
			// Checks run concurrently, so a change seen by several of them
			// reports whichever observed it first.
			if !slices.Contains(strings.Split(tc.want, "|"), reason) || ok != (tc.want == checkCacheHit) {
				t.Fatalf("got ok=%v reason=%q, want %q", ok, reason, tc.want)
			}
		})
	}
}

// A workspace edited between compilation and recording must not be cached
// under the older result.
func TestRecordCheckCacheRejectsEditsAfterCompile(t *testing.T) {
	for name, mutate := range map[string]func(t *testing.T, root string){
		"implementation edit": func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"svc/api/handler.go": "package api\n// edited\n"})
		},
		"new implementation file": func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"svc/late/late.go": "package late\n"})
		},
		"contract edit": func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"alpha/package.scn": checkCacheMembershipPackage + "\n"})
		},
		"new contract source": func(t *testing.T, root string) {
			writeCheckCacheTree(t, root, map[string]string{"alpha/late.scn": "record \"late\" {}\n"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, pinned := newMembershipCheckCache(t)
			must(t, os.Remove(checkCachePath(root)))
			result, err := compiler.CompileUnvalidatedContext(context.Background(), root)
			if err != nil || !result.Valid() {
				t.Fatalf("compile: %v", err)
			}
			verified := generate.Check(result)
			mutate(t, root)
			recordCheckCache(root, pinned, result, verified)
			if _, err := os.Stat(checkCachePath(root)); !os.IsNotExist(err) {
				t.Fatalf("stale result was cached (stat err %v)", err)
			}
		})
	}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCheckCachePinsSQLCOutputToPublishedDigest(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	writeCheckCacheFixture(t, root)
	const query = "db/gen/query.sql.go"
	const original = "package gen\n"
	digest := sqlcDigest([]byte(original))
	receipt, err := json.Marshal(compiler.SQLCArtifactReceipt{
		Kind: "scenery.sqlc-generated", SchemaRevision: compiler.SQLCReceiptSchemaRevision(), Owner: root,
		InputRevision: digest, Tools: map[string]string{"sqlc": digest}, Roots: []string{"db/gen"},
		Files: map[string]string{query: digest},
	})
	must(t, err)
	writeCheckCacheTree(t, root, map[string]string{compiler.SQLCReceiptPath: string(receipt), query: original})
	pinned, err := app.ReadFrameworkVersion(root)
	must(t, err)
	result, err := compiler.CompileUnvalidatedContext(t.Context(), root)
	must(t, err)
	verified := generate.Check(result)
	recordCheckCache(root, pinned, result, verified)
	if _, ok, reason := tryCheckCacheHitDetailed(root, pinned); !ok {
		t.Fatalf("verified SQLC output missed: %s", reason)
	}
	must(t, os.Remove(checkCachePath(root)))
	writeCheckCacheTree(t, root, map[string]string{query: original + "// changed\n"})
	recordCheckCache(root, pinned, result, verified)
	if _, err := os.Stat(checkCachePath(root)); !os.IsNotExist(err) {
		t.Fatalf("cached SQLC output that differs from its receipt: %v", err)
	}
}

func TestCheckCacheRequiresAssistantPackagesAndGeneratedOutputs(t *testing.T) {
	root := copyFixtureRoot(t, "../../../testdata/assistant")
	pinned, err := app.ReadFrameworkVersion(root)
	must(t, err)
	var out bytes.Buffer
	check := func() error {
		out.Reset()
		return runContractCheck(&out, []string{"--app-root", root, "--check", "-o", "json"})
	}
	if err := check(); err != nil {
		t.Fatalf("initial check failed: %v\n%s", err, out.String())
	}
	if _, ok, reason := tryCheckCacheHitDetailed(root, pinned); !ok {
		t.Fatalf("a fresh check should hit: %s", reason)
	}
	source := filepath.Join(root, "assistants", "support")
	lock := filepath.Join(source, "package-lock.json")
	contents, err := os.ReadFile(lock)
	must(t, err)
	must(t, os.Remove(lock))
	if err := check(); err == nil || !strings.Contains(out.String(), "assistant package file is unavailable") {
		t.Fatalf("strict check accepted a missing lockfile: %v %s", err, out.String())
	}
	must(t, os.WriteFile(lock, contents, 0o644))
	pkg := filepath.Join(source, "package.json")
	original, err := os.ReadFile(pkg)
	must(t, err)
	must(t, os.WriteFile(pkg, []byte("{"), 0o644))
	if _, ok, _ := tryCheckCacheHitDetailed(root, pinned); ok {
		t.Fatal("invalid assistant package.json was ignored")
	}
	must(t, os.WriteFile(pkg, original, 0o644))
	other := filepath.Join(root, "assistants", "moved")
	must(t, os.Rename(source, other))
	must(t, os.Symlink(other, source))
	if _, ok, _ := tryCheckCacheHitDetailed(root, pinned); ok {
		t.Fatal("assistant inputs reached through a symlink were accepted")
	}
	must(t, os.Remove(source))
	must(t, os.Rename(other, source))
	if _, ok, reason := tryCheckCacheHitDetailed(root, pinned); !ok {
		t.Fatalf("restored assistant package missed: %s", reason)
	}

	// Simulate a generated output disappearing after verification but
	// before the cache writer captures files claimed by its descriptor.
	result, err := compiler.CompileUnvalidatedContext(t.Context(), root)
	must(t, err)
	checkResult := generate.Check(result)
	verified := checkResult.VerifiedOutputs
	const client = "clients/generated/public_api/client.ts"
	const descriptor = "clients/generated/public_api/scenery.typescript-client-generated.json"
	if verified[client] == "" || verified[descriptor] == "" {
		t.Fatalf("generated client and descriptor were not verified: %v", checkResult.Diagnostics)
	}
	must(t, os.Remove(checkCachePath(root)))
	recordCheckCache(root, pinned, result, checkResult)
	if _, ok, reason := tryCheckCacheHitDetailed(root, pinned); !ok {
		t.Fatalf("control capture missed: %s", reason)
	}
	must(t, os.Remove(checkCachePath(root)))
	clientPath := filepath.Join(root, client)
	// A second descriptor can claim a whole new client after verification.
	// A strict check must still discover and reject the extra output.
	extra := filepath.Join(root, "unverified")
	must(t, os.CopyFS(extra, os.DirFS(filepath.Dir(clientPath))))
	recordCheckCache(root, pinned, result, checkResult)
	if err := check(); err == nil || !strings.Contains(out.String(), "SCN6204") {
		t.Fatalf("strict check accepted a late copy of the client: %v", err)
	}
	must(t, os.RemoveAll(extra))
	for _, change := range []string{"modified", "missing", "both missing"} {
		switch change {
		case "modified":
			must(t, os.WriteFile(clientPath, []byte("unverified client"), 0o644))
		case "missing":
			must(t, os.Remove(clientPath))
		case "both missing":
			must(t, os.Remove(filepath.Join(root, descriptor)))
		}
		recordCheckCache(root, pinned, result, checkResult)
		if _, err := os.Stat(checkCachePath(root)); !os.IsNotExist(err) {
			t.Fatalf("%s generated artifacts were cached: %v", change, err)
		}
	}
}

func TestCheckCacheFollowsVerifiedGoInputsAfterRevert(t *testing.T) {
	root := copyFixtureRoot(t, "../../../testdata/apps/basic")
	generate.SetImplementationProofProducer("test-revert")
	t.Cleanup(func() { generate.SetImplementationProofProducer(build.LinkedFrameworkDigest()) })
	pinned, err := app.ReadFrameworkVersion(root)
	must(t, err)
	path := filepath.Join(root, "service", "api.go")
	original, err := os.ReadFile(path)
	must(t, err)
	for _, data := range [][]byte{original, append(slices.Clone(original), "\n// edit\n"...), original} {
		must(t, os.WriteFile(path, data, 0o644))
		var out bytes.Buffer
		if err := runContractCheck(&out, []string{"--app-root", root, "-o", "json"}); err != nil {
			t.Fatalf("check: %v\n%s", err, out.String())
		}
		if _, ok, reason := tryCheckCacheHitDetailed(root, pinned); !ok {
			t.Fatalf("verified inputs did not hit: %s", reason)
		}
	}

	// An embed candidate affects Go analysis even though this workspace
	// selects only Go files and go.mod for the workspace revision.
	result, err := compiler.Compile(root)
	must(t, err)
	check := generate.Check(result)
	must(t, os.Remove(checkCachePath(root)))
	must(t, os.WriteFile(filepath.Join(root, "service", "new.txt"), []byte("late"), 0o644))
	recordCheckCache(root, pinned, result, check)
	if _, _, reason := tryCheckCacheHitDetailed(root, pinned); reason != checkCacheMissAbsent {
		t.Fatalf("cached a late Go input: %s", reason)
	}
}

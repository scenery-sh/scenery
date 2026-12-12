package compiler

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"scenery.sh/internal/workspacetx"
)

// enableCompileReuseForTest turns reuse on for one test.
func enableCompileReuseForTest(t testing.TB) {
	previous := compileReuseEnabled.Swap(true)
	t.Cleanup(func() {
		compileReuseEnabled.Store(previous)
		forgetCompileReuse()
	})
}

func reuseFixture(t *testing.T, name string) string {
	t.Helper()
	enableCompileReuseForTest(t)
	root := t.TempDir()
	copyTree(t, filepath.Join("testdata", name), root)
	return root
}

func compileForReuse(t *testing.T, root string, declarationsOnly bool) (*Result, bool) {
	t.Helper()
	result, reused, err := compileReusingResult(context.Background(), root, workspacetx.NormalRead, declarationsOnly)
	if err != nil {
		t.Fatal(err)
	}
	return result, reused
}

func writeReuseFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func appendReuseFile(t *testing.T, path, content string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	writeReuseFile(t, path, string(data)+content)
}

func TestCompileReuseHotEqualsColdAndFresh(t *testing.T) {
	for _, name := range []string{"native", "house"} {
		for _, declarationsOnly := range []bool{false, true} {
			root := reuseFixture(t, name)
			cold, reused := compileForReuse(t, root, declarationsOnly)
			if reused || !cold.Valid() {
				t.Fatalf("%s: cold compile reused=%v valid=%v %v", name, reused, cold.Valid(), cold.Diagnostics)
			}
			hot, reused := compileForReuse(t, root, declarationsOnly)
			if !reused {
				t.Fatalf("%s declarationsOnly=%v: unchanged workspace was compiled again", name, declarationsOnly)
			}
			if hot == cold || hot.Manifest == cold.Manifest {
				t.Fatalf("%s: reuse returned shared graph memory", name)
			}
			fresh, err := compileResultWithMode(root, declarationsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for label, want := range map[string]*Result{"cold": cold, "fresh": fresh} {
				if !reflect.DeepEqual(hot, want) {
					t.Fatalf("%s declarationsOnly=%v: reused graph differs from %s compile", name, declarationsOnly, label)
				}
			}
		}
	}
}

func TestCompileReuseIsOffByDefault(t *testing.T) {
	root := t.TempDir()
	copyTree(t, filepath.Join("testdata", "house"), root)
	before := compileReuseCounters()
	for range 2 {
		if _, reused, err := compileReusingResult(context.Background(), root, workspacetx.NormalRead, false); err != nil || reused {
			t.Fatalf("reuse without EnableCompileReuse: reused=%v err=%v", reused, err)
		}
	}
	if compileReuseCounters().stores != before.stores {
		t.Fatal("one-shot compile paid for a remembered copy")
	}
}

func TestCompileReuseServesValidatedEntryPoints(t *testing.T) {
	root := reuseFixture(t, "native")
	before := compileReuseCounters()
	if _, err := CompileContext(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(root); err != nil {
		t.Fatal(err)
	}
	if _, err := CompileUnvalidatedContext(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if hits := compileReuseCounters().hits - before.hits; hits < 2 {
		t.Fatalf("validated and unvalidated entry points reused %d graphs, want at least 2", hits)
	}
}

func TestCompileReuseConcurrentCallersGetEqualPrivateGraphs(t *testing.T) {
	root := reuseFixture(t, "native")
	want, err := compileResultWithMode(root, false)
	if err != nil {
		t.Fatal(err)
	}
	results := make([]*Result, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			result, err := CompileContext(context.Background(), root)
			if err != nil {
				t.Error(err)
				return
			}
			result.Manifest.Resources[0].Spec["caller"] = i
			delete(result.Manifest.Resources[0].Spec, "caller")
			results[i] = result
		})
	}
	wg.Wait()
	for _, result := range results {
		if !reflect.DeepEqual(result, want) {
			t.Fatal("concurrent caller received a graph that differs from a fresh compile")
		}
	}
}

func TestCompileReuseIsolatesCallerMutations(t *testing.T) {
	root := reuseFixture(t, "native")
	cold, _ := compileForReuse(t, root, false)
	hot, reused := compileForReuse(t, root, false)
	if !reused {
		t.Fatal("expected reuse")
	}
	hot.Manifest.Resources[0].Spec["mutated"] = true
	hot.Manifest.Resources = hot.Manifest.Resources[:1]
	hot.Diagnostics = append(hot.Diagnostics, Diagnostic{Code: "SCN0000", Severity: "error"})
	hot.Sources[0].Bytes[0] ^= 0xff
	hot.Sources[0].Blocks[0].Labels = append(hot.Sources[0].Blocks[0].Labels, "mutated")
	again, reused := compileForReuse(t, root, false)
	if !reused {
		t.Fatal("caller mutations of a reused copy must not invalidate the remembered graph")
	}
	if !reflect.DeepEqual(again, cold) {
		t.Fatal("caller mutations leaked into the remembered graph")
	}
}

func TestCompileReuseInvalidatesDeclarationAndImplementationEdits(t *testing.T) {
	root := reuseFixture(t, "native")
	for _, declarationsOnly := range []bool{false, true} {
		compileForReuse(t, root, declarationsOnly)
	}

	// Implementation bytes invalidate only the full revision mode.
	appendReuseFile(t, filepath.Join(root, "house", "service.go"), "\n// edited\n")
	full, reused := compileForReuse(t, root, false)
	if reused {
		t.Fatal("implementation edit reused a full-revision graph")
	}
	declarations, reused := compileForReuse(t, root, true)
	if !reused {
		t.Fatal("implementation edit invalidated a declarations-only graph")
	}
	freshFull, err := compileResultWithMode(root, false)
	if err != nil {
		t.Fatal(err)
	}
	if full.WorkspaceRevision != freshFull.WorkspaceRevision {
		t.Fatal("full graph does not carry the edited implementation revision")
	}
	if declarations.WorkspaceRevision == full.WorkspaceRevision {
		t.Fatal("declarations-only reuse returned a full-mode revision")
	}

	// Package declarations and new source files invalidate both modes. This
	// fixture declares its go_module explicitly, so go.mod is an
	// implementation input only: a declarations-only graph may be reused,
	// and must then equal a fresh compile.
	for _, edit := range []struct {
		apply                func()
		declarationsMayReuse bool
	}{
		{apply: func() { appendReuseFile(t, filepath.Join(root, "house", "package.scn"), "\n# edited\n") }},
		{apply: func() { appendReuseFile(t, filepath.Join(root, "go.mod"), "\n// edited\n") }, declarationsMayReuse: true},
		{apply: func() {
			writeReuseFile(t, filepath.Join(root, "extra.scn"), `http_gateway "internal_api" {
  exposure        = "internet"
  base_path       = "/internal"
  cors            = std.cors.none
  trusted_proxies = std.trusted_proxies.none
  forwarded       = std.forwarded_headers.reject
}
`)
		}},
	} {
		edit.apply()
		for _, declarationsOnly := range []bool{false, true} {
			result, reused := compileForReuse(t, root, declarationsOnly)
			if reused && (!declarationsOnly || !edit.declarationsMayReuse) {
				t.Fatalf("declaration edit reused a stale graph (declarationsOnly=%v)", declarationsOnly)
			}
			fresh, err := compileResultWithMode(root, declarationsOnly)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(result, fresh) {
				t.Fatalf("recompiled graph differs from a fresh compile (declarationsOnly=%v)", declarationsOnly)
			}
		}
	}
	result, _ := compileForReuse(t, root, true)
	found := false
	for _, resource := range result.Manifest.Resources {
		found = found || strings.HasSuffix(resource.Address, "internal_api")
	}
	if !found {
		t.Fatal("new source file did not reach the graph")
	}
}

func TestCompileReuseReplaysObservationsOutsideTheRevision(t *testing.T) {
	root := reuseFixture(t, "native")
	packageJSON := filepath.Join(root, "assistants", "support", "package.json")
	original, err := os.ReadFile(packageJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, declarationsOnly := range []bool{false, true} {
		if result, _ := compileForReuse(t, root, declarationsOnly); !result.Valid() {
			t.Fatalf("fixture invalid: %v", result.Diagnostics)
		}
		// package.json is neither a declaration nor a revision input.
		writeReuseFile(t, packageJSON, "{")
		result, reused := compileForReuse(t, root, declarationsOnly)
		if reused || result.Valid() {
			t.Fatalf("invalid assistant package.json reused=%v valid=%v (declarationsOnly=%v)", reused, result.Valid(), declarationsOnly)
		}
		writeReuseFile(t, packageJSON, string(original))
		if result, _ := compileForReuse(t, root, declarationsOnly); !result.Valid() {
			t.Fatalf("restored fixture invalid: %v", result.Diagnostics)
		}
	}

	// A declared directory replaced by a symlink to identical content fails
	// the symlink-free check of a fresh compile; reuse must not hide that.
	compileForReuse(t, root, true)
	assistant := filepath.Join(root, "assistants", "support")
	moved := filepath.Join(t.TempDir(), "support")
	if err := os.Rename(assistant, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, assistant); err != nil {
		t.Fatal(err)
	}
	result, reused := compileForReuse(t, root, true)
	if reused || result.Valid() {
		t.Fatalf("symlinked assistant source reused=%v valid=%v", reused, result.Valid())
	}
}

func TestCompileReuseNeverHidesFailures(t *testing.T) {
	root := reuseFixture(t, "native")
	compileForReuse(t, root, false)

	config := filepath.Join(root, ".scenery.json")
	original, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	writeReuseFile(t, config, "{")
	for range 2 {
		if _, reused, err := compileReusingResult(context.Background(), root, workspacetx.NormalRead, false); err == nil || reused {
			t.Fatalf("malformed .scenery.json: reused=%v err=%v", reused, err)
		}
	}
	writeReuseFile(t, config, string(original))

	before := compileReuseCounters()
	appendReuseFile(t, filepath.Join(root, "app.scn"), "\nbroken {\n")
	for range 2 {
		result, reused := compileForReuse(t, root, false)
		if reused || result.Valid() {
			t.Fatalf("syntax error reused=%v valid=%v", reused, result.Valid())
		}
	}
	if compileReuseCounters().stores != before.stores && lookupCompileReuse(compileReuseKey{root: root}) != nil {
		t.Fatal("an invalid graph was remembered")
	}
}

func TestCompileReuseSkipsOpaqueCompiles(t *testing.T) {
	root := reuseFixture(t, "house")
	result, err := compileResultWithMode(root, false)
	if err != nil {
		t.Fatal(err)
	}
	recorder := startCompileRecorder()
	markCompileOpaque()
	observations, opaque := recorder.stop()
	if !opaque {
		t.Fatal("registry cache reads must make the compile opaque")
	}
	key := compileReuseKey{root: root}
	rememberCompile(key, result, observations, opaque)
	if lookupCompileReuse(key) != nil {
		t.Fatal("opaque compile was remembered")
	}
}

func BenchmarkCompileReuse(b *testing.B) {
	enableCompileReuseForTest(b)
	for _, name := range []string{"testdata/native", "testdata/house", "../../examples/shortlink"} {
		root, err := filepath.Abs(name)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := Compile(root); err != nil {
			b.Fatal(err)
		}
		b.Run(name+"/without-reuse", func(b *testing.B) {
			for b.Loop() {
				result, err := compileResultWithMode(root, false)
				if err != nil {
					b.Fatal(err)
				}
				if unchanged, err := SnapshotUnchanged(result); !unchanged || err != nil {
					b.Fatal(unchanged, err)
				}
			}
		})
		b.Run(name+"/cold", func(b *testing.B) {
			for b.Loop() {
				forgetCompileReuse()
				if _, err := Compile(root); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(name+"/hot", func(b *testing.B) {
			for b.Loop() {
				if _, err := Compile(root); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

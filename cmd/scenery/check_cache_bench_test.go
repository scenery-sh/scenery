package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"scenery.sh/internal/app"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/generate"
)

// BenchmarkCheckCacheLargeMonorepo measures check-cache lookups on a
// generated monorepo shaped like a large polyglot application: 44 contract
// modules (~2k graph resources), Go services selected by the workspace
// revision rules, a large TypeScript tree with build output, and node_modules
// (~7k directories, ~170k entries at scale 1). The tree is deterministic and
// built in a temporary directory; nothing outside it is read.
//
// Pass -short to reduce the non-contract tree for a quick local check.
//
//	go test ./cmd/scenery -run '^$' \
//	  -bench BenchmarkCheckCacheLargeMonorepo -benchtime 20x
func BenchmarkCheckCacheLargeMonorepo(b *testing.B) {
	scale := 1.0
	if testing.Short() {
		scale = 0.1
	}
	root := b.TempDir()
	dirs, entries := writeLargeMonorepoFixture(b, root, scale)
	b.Logf("fixture: %d dirs, %d entries", dirs, entries)

	var out bytes.Buffer
	if err := runContractCheck(&out, []string{"--app-root", root, "-o", "json"}); err != nil {
		b.Fatalf("initial check failed: %v\n%s", err, out.String())
	}
	pinned, err := app.ReadFrameworkVersion(root)
	if err != nil {
		b.Fatal(err)
	}
	expect := func(b *testing.B, want string) {
		if _, _, reason := tryCheckCacheHitDetailed(root, pinned); reason != want {
			b.Fatalf("reason = %q, want %q", reason, want)
		}
	}
	expect(b, checkCacheHit)

	b.Run("warm_unchanged", func(b *testing.B) {
		for b.Loop() {
			expect(b, checkCacheHit)
		}
	})

	// Build output churn: hashed asset renames plus a new and a removed
	// chunk directory per iteration. None of it is selected, so it must hit.
	b.Run("unrelated_js_churn", func(b *testing.B) {
		assets := filepath.Join(root, "web/apps/a00/dist/assets")
		i := 0
		for b.Loop() {
			from := filepath.Join(assets, fmt.Sprintf("chunk-%04d.js", i%2))
			to := filepath.Join(assets, fmt.Sprintf("chunk-%04d.js", (i+1)%2))
			must(b, os.Rename(from, to))
			chunk := filepath.Join(root, "web/apps/a00/dist", fmt.Sprintf("build-%d", i))
			must(b, os.MkdirAll(chunk, 0o755))
			must(b, os.WriteFile(filepath.Join(chunk, "index.js"), []byte("x"), 0o644))
			if i > 0 {
				must(b, os.RemoveAll(filepath.Join(root, "web/apps/a00/dist", fmt.Sprintf("build-%d", i-1))))
			}
			expect(b, checkCacheHit)
			i++
		}
	})

	b.Run("implementation_edit", func(b *testing.B) {
		path := filepath.Join(root, "services/s00/p00/f00.go")
		original, err := os.ReadFile(path)
		must(b, err)
		b.Cleanup(func() { must(b, os.WriteFile(path, original, 0o644)) })
		i := 0
		for b.Loop() {
			must(b, os.WriteFile(path, fmt.Appendf(append([]byte(nil), original...), "// edit %d\n", i), 0o644))
			expect(b, checkCacheMissFileChanged)
			i++
		}
	})

	b.Run("new_nested_go_file", func(b *testing.B) {
		dir := filepath.Join(root, "services/s00/added/deep")
		b.Cleanup(func() { must(b, os.RemoveAll(filepath.Join(root, "services/s00/added"))) })
		for b.Loop() {
			must(b, os.MkdirAll(dir, 0o755))
			must(b, os.WriteFile(filepath.Join(dir, "new.go"), []byte("package deep\n"), 0o644))
			expect(b, checkCacheMissMembership)
			must(b, os.RemoveAll(filepath.Join(root, "services/s00/added")))
		}
	})

	b.Run("contract_edit", func(b *testing.B) {
		path := filepath.Join(root, "contracts/m00/package.scn")
		original, err := os.ReadFile(path)
		must(b, err)
		b.Cleanup(func() { must(b, os.WriteFile(path, original, 0o644)) })
		i := 0
		for b.Loop() {
			must(b, os.WriteFile(path, fmt.Appendf(append([]byte(nil), original...), "# edit %d\n", i), 0o644))
			expect(b, checkCacheMissFileChanged)
			i++
		}
	})

	b.Run("record", func(b *testing.B) {
		result, err := compiler.CompileUnvalidatedContext(context.Background(), root)
		if err != nil || !result.Valid() {
			b.Fatalf("compile: %v", err)
		}
		verified := generate.Check(result).VerifiedOutputs
		for b.Loop() {
			recordCheckCache(root, pinned, result, verified)
		}
		expect(b, checkCacheHit)
	})

	b.Run("cold_check", func(b *testing.B) {
		for b.Loop() {
			must(b, os.Remove(checkCachePath(root)))
			var out bytes.Buffer
			if err := runContractCheck(&out, []string{"--app-root", root, "-o", "json", "--quiet"}); err != nil {
				b.Fatalf("check failed: %v\n%s", err, out.String())
			}
		}
		expect(b, checkCacheHit)
	})
}

// writeLargeMonorepoFixture writes the deterministic benchmark tree and
// returns its directory and entry counts.
func writeLargeMonorepoFixture(b *testing.B, root string, scale float64) (int, int) {
	b.Helper()
	n := func(base int) int { return max(1, int(float64(base)*scale)) }
	mkdir := func(rel string) string {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		must(b, os.MkdirAll(abs, 0o755))
		return abs
	}
	write := func(dir, name, content string) {
		must(b, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}

	const modules, recordsPerModule = 44, 44
	var appScn strings.Builder
	appScn.WriteString(`application "benchmono" {}
workspace {
  implementation_root "application" {
    path             = "."
    revision_include = ["**/*.go", "go.mod", "go.sum"]
  }
}
`)
	for m := range modules {
		fmt.Fprintf(&appScn, "module \"m%02d\" {\n  source = \"./contracts/m%02d\"\n}\n", m, m)
		dir := mkdir(fmt.Sprintf("contracts/m%02d", m))
		var pkg strings.Builder
		fmt.Fprintf(&pkg, "package \"m%02d\" {}\n", m)
		for r := range recordsPerModule {
			fmt.Fprintf(&pkg, "record \"r%02d\" {\n  field \"id\" {\n    type = string\n  }\n  field \"ok\" {\n    type = bool\n  }\n}\n", r)
		}
		write(dir, "package.scn", pkg.String())
	}
	write(root, "app.scn", appScn.String())
	write(root, "go.mod", "module example.test/benchmono\n\ngo 1.27.0\n")
	write(root, "go.sum", "")

	// Go services: selected by the revision rules.
	for s := range n(40) {
		for p := range 15 {
			dir := mkdir(fmt.Sprintf("services/s%02d/p%02d", s, p))
			for f := range 8 {
				write(dir, fmt.Sprintf("f%02d.go", f), fmt.Sprintf("package p%02d\n\nconst F%02d = %d\n", p, f, s*1000+p*10+f))
			}
			write(dir, "README.md", "service docs")
		}
	}
	// TypeScript sources and build output: walked but not selected.
	for a := range n(20) {
		for d := range 120 {
			dir := mkdir(fmt.Sprintf("web/apps/a%02d/src/feature%03d", a, d))
			for f := range 30 {
				write(dir, fmt.Sprintf("c%02d.tsx", f), "export {}\n")
			}
		}
		assets := mkdir(fmt.Sprintf("web/apps/a%02d/dist/assets", a))
		for f := range 300 {
			write(assets, fmt.Sprintf("chunk-%04d.js", f), "x")
		}
	}
	// Installed dependencies: skipped by the workspace walks.
	for p := range n(2000) {
		dir := mkdir(fmt.Sprintf("web/node_modules/pkg%04d/lib", p))
		for f := range 36 {
			write(dir, fmt.Sprintf("m%02d.js", f), "x")
		}
	}
	dirs, entries := 0, 0
	must(b, filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err == nil {
			entries++
			if entry.IsDir() {
				dirs++
			}
		}
		return err
	}))
	return dirs, entries
}

// Command wasm-validator projects the trusted Host shapes for the offline Wasm adapter.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"scenery.sh/internal/compiler"
	"scenery.sh/internal/contract"
	"scenery.sh/internal/workerplan"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./scripts/wasm-validator APP")
		os.Exit(2)
	}
	if err := export(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func export(app string) error {
	root, err := filepath.Abs(app)
	if err != nil {
		return err
	}
	compiled, err := compiler.Compile(root)
	if err != nil {
		return err
	}
	if !compiled.Valid() {
		for _, d := range compiled.Diagnostics {
			if d.Severity == "error" {
				return fmt.Errorf("%s %s: %s", d.Code, d.Path, d.Message)
			}
		}
		return fmt.Errorf("no valid contract for %s", root)
	}
	types, err := workerplan.ProjectTypes(compiled.Manifest)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(struct {
		Revision string                 `json:"contract_revision"`
		Types    contract.ManifestTypes `json:"types"`
	}{compiled.Manifest.ContractRevision, types})
}

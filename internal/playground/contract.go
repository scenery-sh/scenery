// Package playground serves the local API editor and projects its wire contract.
package playground

import (
	"encoding/json"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/contract"
	"scenery.sh/internal/graph"
	"scenery.sh/internal/workerplan"
)

func Contract(manifest *graph.Manifest) ([]byte, error) {
	types, err := workerplan.ProjectTypes(manifest)
	if err != nil {
		return nil, err
	}
	// Operation inputs use the same qualified names as the execution plan.
	resources := cp.ResourcesByAddress(manifest)
	operations := make(map[string]string)
	for _, op := range manifest.Resources {
		if op.Kind == "scenery.operation" {
			input := workerplan.TypeExpression(resources, op.Module, op.Spec["input"])
			if _, ok := types[input]; ok {
				operations[op.Address] = input
			}
		}
	}
	return json.Marshal(struct {
		Operations map[string]string      `json:"operations"`
		Revision   string                 `json:"contract_revision"`
		Types      contract.ManifestTypes `json:"types"`
	}{Operations: operations, Revision: manifest.ContractRevision, Types: types})
}

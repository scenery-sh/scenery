// Package generateapi is the stdlib-only generate leaf: shared types,
// runtime-integration plans and assistant-asset
// descriptors. Heavy codegen stays in internal/generate.
package generateapi

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
)

// DevMonolithWorkerGroup is the synthetic worker_group name used when
// development.worker_mode is "monolith".
const DevMonolithWorkerGroup = "dev-monolith"

// DefaultPackedWorkerGroup is the synthetic worker_group name used when
// Go worker packing is active ("packed" mode, the default for dev and prod).
const DefaultPackedWorkerGroup = "packed"

// ApplyGoWorkerMode transforms plan according to the resolved Go worker mode:
//   - "monolith": collapses all Go services into one dev-monolith process.
//   - "isolated": keeps every ungrouped Go service in its own standalone process.
//   - "packed" (or ""): packs ungrouped, non-isolated Go services into one shared
//     process while preserving explicit worker_group and isolation = "process".
func ApplyGoWorkerMode(plan RuntimeIntegrationPlan, mode string) RuntimeIntegrationPlan {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "monolith":
		return CollapseIntoWorkerGroup(plan, DevMonolithWorkerGroup)
	case "isolated":
		return plan
	default:
		return PackUngroupedIntoWorkerGroup(plan, DefaultPackedWorkerGroup)
	}
}

// PackUngroupedIntoWorkerGroup merges standalone Go services that neither
// declare an explicit worker_group nor opt into isolation = "process" into one
// co-located worker group when at least two such services exist. Explicit
// worker_group processes and process-isolated services remain separate.
func PackUngroupedIntoWorkerGroup(plan RuntimeIntegrationPlan, group string) RuntimeIntegrationPlan {
	group = strings.TrimSpace(group)
	if len(plan.Services) <= 1 || group == "" {
		return plan
	}
	packableCount := 0
	for _, svc := range plan.Services {
		if svc.WorkerGroup == "" && !svc.Isolated {
			packableCount++
		}
	}
	if packableCount <= 1 {
		return plan
	}
	var kept []ServiceProcessPlan
	var toPack []ServiceProcessPlan
	for _, svc := range plan.Services {
		if (svc.WorkerGroup == "" && !svc.Isolated) || svc.WorkerGroup == group {
			toPack = append(toPack, svc)
			continue
		}
		kept = append(kept, svc)
	}
	merged := CollapseIntoWorkerGroup(RuntimeIntegrationPlan{
		ContractRevision: plan.ContractRevision,
		Services:         toPack,
	}, group)
	kept = append(kept, merged.Services...)
	return RuntimeIntegrationPlan{
		ContractRevision: plan.ContractRevision,
		Services:         kept,
	}
}

// CollapseIntoWorkerGroup merges every Go service process in plan into a single
// co-located worker group process. Production plans remain untouched; dev
// monolith mode uses this to link one Go binary instead of N.
func CollapseIntoWorkerGroup(plan RuntimeIntegrationPlan, group string) RuntimeIntegrationPlan {
	if len(plan.Services) <= 1 || strings.TrimSpace(group) == "" {
		return plan
	}
	var adapters []ServiceAdapterPlan
	hostedSet := map[string]bool{}
	coveredSet := map[string]bool{}
	for _, svc := range plan.Services {
		if len(svc.Adapters) > 0 {
			for _, adapter := range svc.Adapters {
				if !hostedSet[adapter.Address] {
					hostedSet[adapter.Address] = true
					adapters = append(adapters, adapter)
				}
				for _, addr := range adapter.RequiredAddresses {
					coveredSet[addr] = true
				}
			}
		} else {
			if !hostedSet[svc.Address] {
				hostedSet[svc.Address] = true
				adapters = append(adapters, ServiceAdapterPlan{
					Address:           svc.Address,
					ContractRevision:  svc.ContractRevision,
					AdapterImport:     svc.AdapterImport,
					RequiredAddresses: append([]string(nil), svc.RequiredAddresses...),
				})
			}
			for _, addr := range svc.RequiredAddresses {
				coveredSet[addr] = true
			}
		}
	}
	if len(adapters) <= 1 {
		return plan
	}
	sort.Slice(adapters, func(i, j int) bool { return adapters[i].Address < adapters[j].Address })
	hosted := make([]string, len(adapters))
	for i, adapter := range adapters {
		hosted[i] = adapter.Address
	}
	covered := make([]string, 0, len(coveredSet))
	for addr := range coveredSet {
		covered = append(covered, addr)
	}
	sort.Strings(covered)
	sum := sha256.Sum256([]byte(group))
	return RuntimeIntegrationPlan{
		ContractRevision: plan.ContractRevision,
		Services: []ServiceProcessPlan{{
			Address:           "group/" + group,
			Name:              fmt.Sprintf("group_%s_%x", strings.ReplaceAll(group, "-", "_"), sum[:4]),
			ContractRevision:  plan.ContractRevision,
			AdapterImport:     adapters[0].AdapterImport,
			RequiredAddresses: covered,
			WorkerGroup:       group,
			HostedServices:    hosted,
			Adapters:          adapters,
		}},
	}
}

// GoWorkspaceProjection shares one rendered artifact set between private
// workspace preparation and native package analysis for that preparation.
type GoWorkspaceProjection struct {
	Files map[string][]byte
}

// RuntimeIntegrationPlan lists the Worker ABI v1 process of every native Go
// service so codegen can render one entrypoint per service.
type RuntimeIntegrationPlan struct {
	ContractRevision string
	Services         []ServiceProcessPlan
}

// ServiceAdapterPlan identifies one generated Go service adapter linked into a
// worker process (either a standalone service worker or a co-located worker_group).
type ServiceAdapterPlan struct {
	Address           string
	ContractRevision  string
	AdapterImport     string
	RequiredAddresses []string
}

// ServiceProcessPlan identifies the generated adapter(s) a service process
// registers and the exact contract resources that process must cover.
type ServiceProcessPlan struct {
	Address string
	Name    string
	// ContractRevision is the service contract revision the adapter
	// implements (compiler.ServiceContractRevision).
	ContractRevision  string
	AdapterImport     string
	RequiredAddresses []string
	WorkerGroup       string               `json:",omitempty"`
	Isolated          bool                 `json:",omitempty"`
	HostedServices    []string             `json:",omitempty"`
	Adapters          []ServiceAdapterPlan `json:",omitempty"`
}

package generateapi

import "testing"

func TestCollapseIntoWorkerGroupMergesStandaloneAndGroupedServices(t *testing.T) {
	plan := RuntimeIntegrationPlan{
		ContractRevision: "sha256:abc",
		Services: []ServiceProcessPlan{
			{
				Address:           "maps/service/maps",
				Name:              "maps",
				ContractRevision:  "sha256:maps",
				AdapterImport:     "example.com/app/gen/maps_adapter",
				RequiredAddresses: []string{"maps/service/maps"},
			},
			{
				Address:           "group/solar-core",
				Name:              "group_solar_core_1234",
				ContractRevision:  "sha256:abc",
				AdapterImport:     "example.com/app/gen/projects_adapter",
				RequiredAddresses: []string{"projects/service/projects", "teams/service/teams"},
				WorkerGroup:       "solar-core",
				HostedServices:    []string{"projects/service/projects", "teams/service/teams"},
				Adapters: []ServiceAdapterPlan{
					{Address: "projects/service/projects", ContractRevision: "sha256:p", AdapterImport: "example.com/app/gen/projects_adapter", RequiredAddresses: []string{"projects/service/projects"}},
					{Address: "teams/service/teams", ContractRevision: "sha256:t", AdapterImport: "example.com/app/gen/teams_adapter", RequiredAddresses: []string{"teams/service/teams"}},
				},
			},
		},
	}

	collapsed := CollapseIntoWorkerGroup(plan, DevMonolithWorkerGroup)
	if len(collapsed.Services) != 1 {
		t.Fatalf("expected 1 collapsed service, got %d", len(collapsed.Services))
	}
	only := collapsed.Services[0]
	if only.Address != "group/dev-monolith" || only.WorkerGroup != DevMonolithWorkerGroup {
		t.Fatalf("unexpected group identity: %+v", only)
	}
	if len(only.HostedServices) != 3 || len(only.Adapters) != 3 {
		t.Fatalf("expected 3 hosted services and adapters, got hosted=%v adapters=%d", only.HostedServices, len(only.Adapters))
	}
	if len(only.RequiredAddresses) != 3 {
		t.Fatalf("expected 3 required addresses, got %v", only.RequiredAddresses)
	}
}

func TestPackUngroupedIntoWorkerGroupPreservesExplicitGroupsAndIsolatedServices(t *testing.T) {
	plan := RuntimeIntegrationPlan{
		ContractRevision: "sha256:abc",
		Services: []ServiceProcessPlan{
			{
				Address:           "orders/service/orders",
				Name:              "orders",
				ContractRevision:  "sha256:orders",
				AdapterImport:     "example.com/app/gen/orders_adapter",
				RequiredAddresses: []string{"orders/service/orders"},
			},
			{
				Address:           "billing/service/billing",
				Name:              "billing",
				ContractRevision:  "sha256:billing",
				AdapterImport:     "example.com/app/gen/billing_adapter",
				RequiredAddresses: []string{"billing/service/billing"},
			},
			{
				Address:           "ml/service/ml",
				Name:              "ml",
				ContractRevision:  "sha256:ml",
				AdapterImport:     "example.com/app/gen/ml_adapter",
				RequiredAddresses: []string{"ml/service/ml"},
				Isolated:          true,
			},
			{
				Address:           "group/core",
				Name:              "group_core_1234",
				ContractRevision:  "sha256:abc",
				AdapterImport:     "example.com/app/gen/core_adapter",
				RequiredAddresses: []string{"core/service/core"},
				WorkerGroup:       "core",
				HostedServices:    []string{"core/service/core"},
				Adapters: []ServiceAdapterPlan{
					{Address: "core/service/core", ContractRevision: "sha256:c", AdapterImport: "example.com/app/gen/core_adapter", RequiredAddresses: []string{"core/service/core"}},
				},
			},
		},
	}

	packed := ApplyGoWorkerMode(plan, "packed")
	if len(packed.Services) != 3 {
		t.Fatalf("expected 3 processes (isolated ml, explicit group/core, default group/packed), got %d: %+v", len(packed.Services), packed.Services)
	}
	byAddr := map[string]ServiceProcessPlan{}
	for _, svc := range packed.Services {
		byAddr[svc.Address] = svc
	}
	if !byAddr["ml/service/ml"].Isolated {
		t.Fatalf("expected ml service to stay isolated: %+v", byAddr["ml/service/ml"])
	}
	if byAddr["group/core"].WorkerGroup != "core" {
		t.Fatalf("expected explicit group/core to stay intact: %+v", byAddr["group/core"])
	}
	defaultPacked := byAddr["group/packed"]
	if defaultPacked.WorkerGroup != DefaultPackedWorkerGroup || len(defaultPacked.HostedServices) != 2 {
		t.Fatalf("expected orders+billing in group/packed, got %+v", defaultPacked)
	}

	isolated := ApplyGoWorkerMode(plan, "isolated")
	if len(isolated.Services) != 4 {
		t.Fatalf("expected isolated mode to keep all 4 processes, got %d", len(isolated.Services))
	}

	monolith := ApplyGoWorkerMode(plan, "monolith")
	if len(monolith.Services) != 1 || monolith.Services[0].Address != "group/dev-monolith" || len(monolith.Services[0].HostedServices) != 4 {
		t.Fatalf("expected monolith mode to collapse all 4 services, got %+v", monolith.Services)
	}
}

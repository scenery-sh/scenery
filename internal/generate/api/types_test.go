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

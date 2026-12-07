package codegen

import (
	"strings"
	"testing"

	"scenery.sh/internal/app"
	generateapi "scenery.sh/internal/generate/api"
)

func TestGenerateGroupedWorkerMainLinksAllAdapters(t *testing.T) {
	plan := generateapi.RuntimeIntegrationPlan{
		ContractRevision: "sha256:contract",
		Services: []generateapi.ServiceProcessPlan{
			{
				Address:           "group/core",
				Name:              "group_core",
				ContractRevision:  "sha256:contract",
				AdapterImport:     "example.com/app/gen/orders_adapter",
				RequiredAddresses: []string{"orders/service/orders", "billing/service/billing"},
				WorkerGroup:       "core",
				HostedServices:    []string{"billing/service/billing", "orders/service/orders"},
				Adapters: []generateapi.ServiceAdapterPlan{
					{Address: "billing/service/billing", ContractRevision: "sha256:b", AdapterImport: "example.com/app/gen/billing_adapter", RequiredAddresses: []string{"billing/service/billing"}},
					{Address: "orders/service/orders", ContractRevision: "sha256:o", AdapterImport: "example.com/app/gen/orders_adapter", RequiredAddresses: []string{"orders/service/orders"}},
				},
			},
		},
	}
	out, err := Generate("app", app.Config{}, plan, nil)
	if err != nil {
		t.Fatalf("Generate grouped worker failed: %v", err)
	}
	src := string(out.Generated[ProcessMainRoot+"/services/group_core/main.go"])
	for _, want := range []string{
		`scenerycomposition0 "example.com/app/gen/billing_adapter"`,
		`scenerycomposition1 "example.com/app/gen/orders_adapter"`,
		`scenerycomposition0.Register(contractRegistry)`,
		`scenerycomposition1.Register(contractRegistry)`,
		`sceneryruntime.MainGoWorkerGroup(`,
		`"group/core"`,
		`"billing/service/billing"`,
		`"orders/service/orders"`,
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("grouped worker main missing %q:\n%s", want, src)
		}
	}
}

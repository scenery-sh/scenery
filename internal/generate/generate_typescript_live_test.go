package generate

import (
	"strings"
	"testing"
)

func TestRenderTSLiveClientTypesClientVisibleEventsAndIsBrandNeutral(t *testing.T) {
	resources := []Resource{
		{
			Address: "orders/event/created",
			Kind:    "scenery.event",
			Spec: map[string]any{
				"external_name":  "orders.created",
				"client_visible": true,
			},
		},
		{
			Address: "orders/event/internal_audit",
			Kind:    "scenery.event",
			Spec: map[string]any{
				"external_name":  "orders.internal_audit",
				"client_visible": false,
			},
		},
		{
			Address: "designs/event/sim_done",
			Kind:    "scenery.event",
			Spec: map[string]any{
				"external_name":  "designs.simulation_completed",
				"client_visible": true,
			},
		},
	}

	source := renderTSLiveClient(resources)
	if strings.Contains(strings.ToLower(source), "scenery") {
		t.Fatal("generated live.ts must remain brand-neutral")
	}
	wantUnion := `export type ClientVisibleEventName = "designs.simulation_completed" | "orders.created";`
	if !strings.Contains(source, wantUnion) {
		t.Fatalf("missing expected ClientVisibleEventName union:\n%s", source)
	}
	if strings.Contains(source, "orders.internal_audit") {
		t.Fatal("non-client_visible event leaked into ClientVisibleEventName")
	}
	for _, want := range []string{
		"export function subscribeLiveJob(",
		"export function waitForLiveJob(",
		"export function subscribeLiveEvents",
		"/_live/jobs/",
		"/_live/events",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("live.ts missing %q", want)
		}
	}
}

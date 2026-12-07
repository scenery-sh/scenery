package generate

import (
	"strings"
	"testing"
)

func TestRenderTSLiveClientTypesClientVisibleEventsAndIsBrandNeutral(t *testing.T) {
	resources := []Resource{
		{
			Address: "orders/record/order_created",
			Module:  "orders",
			Kind:    "scenery.record",
			Name:    "order_created",
			Spec: map[string]any{
				"field": []any{
					map[string]any{"name": "order_id", "type": map[string]any{"$ref": "string"}},
					map[string]any{"name": "amount_cents", "type": map[string]any{"$ref": "int64"}},
					map[string]any{"name": "note", "type": map[string]any{"$ref": "optional(string)"}},
					map[string]any{"name": "secret_token", "type": map[string]any{"$ref": "string"}},
				},
			},
		},
		{
			Address: "orders/event/created",
			Module:  "orders",
			Kind:    "scenery.event",
			Spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.order_created"},
				"external_name":         "orders.created",
				"client_visible":        true,
				"client_visible_fields": []any{"order_id", "amount_cents", "note"},
			},
		},
		{
			Address: "orders/event/internal_audit",
			Module:  "orders",
			Kind:    "scenery.event",
			Spec: map[string]any{
				"external_name":  "orders.internal_audit",
				"client_visible": false,
			},
		},
		{
			Address: "designs/event/sim_done",
			Module:  "designs",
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
	if strings.Contains(source, "secret_token") {
		t.Fatal("unlisted payload field leaked into ClientVisibleEventPayloads")
	}
	for _, want := range []string{
		`readonly "orders.created": Readonly<{`,
		`readonly "order_id": string;`,
		`readonly "amount_cents": number;`,
		`readonly "note"?: string;`,
		`export type LiveTenantEventPayload<`,
		`export type LiveConnectionState =`,
		`onReconnect?: () => void;`,
		`onStateChange?: (state: LiveConnectionState) => void;`,
		`frame.event !== parsed.event`,
		"export function subscribeLiveJob(",
		"export function waitForLiveJob(",
		"export function subscribeLiveEvents",
		"/_live/jobs/",
		"/_live/events",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("live.ts missing %q:\n%s", want, source)
		}
	}
}

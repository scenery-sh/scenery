package compiler

import (
	"slices"
	"testing"
)

func TestValidateEventClientVisibleFields(t *testing.T) {
	record := Resource{
		Module:  "orders",
		Kind:    "scenery.record",
		Name:    "order_payload",
		Address: "orders/record/order_payload",
		Spec: map[string]any{
			"field": []any{
				map[string]any{"name": "order_id", "type": map[string]any{"$ref": "string"}},
				map[string]any{"name": "status", "type": map[string]any{"$ref": "string"}},
			},
		},
	}

	cases := []struct {
		name      string
		spec      map[string]any
		wantCodes []string
	}{
		{
			name: "valid whitelisted fields",
			spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.order_payload"},
				"external_name":         "orders.updated",
				"client_visible":        true,
				"client_visible_fields": []any{"order_id", "status"},
			},
		},
		{
			name: "requires client_visible true",
			spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.order_payload"},
				"external_name":         "orders.updated",
				"client_visible":        false,
				"client_visible_fields": []any{"order_id"},
			},
			wantCodes: []string{"SCN2316"},
		},
		{
			name: "rejects unknown field",
			spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.order_payload"},
				"external_name":         "orders.updated",
				"client_visible":        true,
				"client_visible_fields": []any{"order_id", "missing_field"},
			},
			wantCodes: []string{"SCN2316"},
		},
		{
			name: "rejects duplicate field",
			spec: map[string]any{
				"payload":               map[string]any{"$ref": "record.order_payload"},
				"external_name":         "orders.updated",
				"client_visible":        true,
				"client_visible_fields": []any{"order_id", "order_id"},
			},
			wantCodes: []string{"SCN2316"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			event := Resource{
				Module:  "orders",
				Kind:    "scenery.event",
				Name:    "updated",
				Address: "orders/event/updated",
				Spec:    tc.spec,
			}
			resources := []Resource{record, event}
			byAddr := map[string]Resource{
				record.Address: record,
				event.Address:  event,
			}
			diags := validateDomainEvents(resources, byAddr)
			var got []string
			for _, d := range diags {
				got = append(got, d.Code)
			}
			if !slices.Equal(got, tc.wantCodes) {
				t.Fatalf("got diagnostic codes %v (diags=%+v), want %v", got, diags, tc.wantCodes)
			}
		})
	}
}

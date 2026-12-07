package generate

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type tsSyncUpdateRule struct {
	Target    string            `json:"target"`
	Mode      string            `json:"mode"`
	TargetKey string            `json:"targetKey,omitempty"`
	SourceKey string            `json:"sourceKey,omitempty"`
	ListField string            `json:"listField,omitempty"`
	FieldMap  map[string]string `json:"fieldMap,omitempty"`
}

type tsSyncMetadataSpec struct {
	OperationEntities    map[string][]string           `json:"operationEntities"`
	EntityOperations     map[string][]string           `json:"entityOperations"`
	MutationInvalidates  map[string][]string           `json:"mutationInvalidates"`
	EventInvalidates     map[string][]string           `json:"eventInvalidates"`
	MutationUpdates      map[string][]tsSyncUpdateRule `json:"mutationUpdates"`
	EventUpdates         map[string][]tsSyncUpdateRule `json:"eventUpdates"`
	LiveEvents           []string                      `json:"liveEvents"`
}

func renderTSSyncClient(target Resource, bindings, resources []Resource) string {
	className := goName(target.Name) + "Client"
	syncClassName := goName(target.Name) + "SyncClient"
	allMethods := tsClientMethods(bindings, resources)

	// Exclude stream_out operations from cacheable query/mutation maps.
	var methods []tsClientMethod
	for _, m := range allMethods {
		if streamOut, _ := m.descriptor["streamOut"].(bool); streamOut {
			continue
		}
		methods = append(methods, m)
	}

	syncMeta, entityNames := buildTSSyncMetadata(bindings, resources)

	var b strings.Builder
	b.WriteString("// Code generated for the application. DO NOT EDIT.\n")
	fmt.Fprintf(&b, "import { %s, type %sOptions } from \"./client.js\";\n", className, className)
	b.WriteString("import {\n")
	b.WriteString("  isTerminalLiveJobState,\n")
	b.WriteString("  subscribeLiveEvents,\n")
	b.WriteString("  subscribeLiveJob,\n")
	b.WriteString("  type ClientVisibleEventName,\n")
	b.WriteString("  type LiveConnectionState,\n")
	b.WriteString("  type LiveJobEvent,\n")
	b.WriteString("  type LiveStreamBaseOptions,\n")
	b.WriteString("  type LiveTenantEvent,\n")
	b.WriteString("} from \"./live.js\";\n")
	b.WriteString("import * as Runtime from \"./runtime.js\";\n")
	b.WriteString("import type * as Types from \"./types.js\";\n\n")

	if len(methods) > 0 {
		b.WriteString("export interface SyncOperationMap {\n")
		for _, m := range methods {
			fmt.Fprintf(&b, "  readonly %s: {\n", m.name)
			fmt.Fprintf(&b, "    readonly input: Types.%sInput;\n", m.operationName)
			fmt.Fprintf(&b, "    readonly outcome: Types.%sOutcome;\n", m.operationName)
			fmt.Fprintf(&b, "    readonly value: Runtime.OutcomeValue<Types.%sOutcome>;\n", m.operationName)
			b.WriteString("  };\n")
		}
		b.WriteString("}\n\n")
		b.WriteString("export type SyncOperationName = keyof SyncOperationMap;\n")
		b.WriteString("export type SyncOperationInput<Name extends SyncOperationName> = SyncOperationMap[Name][\"input\"];\n")
		b.WriteString("export type SyncOperationOutcome<Name extends SyncOperationName> = SyncOperationMap[Name][\"outcome\"];\n")
		b.WriteString("export type SyncOperationValue<Name extends SyncOperationName> = SyncOperationMap[Name][\"value\"];\n\n")
	} else {
		b.WriteString("export type SyncOperationMap = Readonly<Record<never, never>>;\n")
		b.WriteString("export type SyncOperationName = never;\n")
		b.WriteString("export type SyncOperationInput<Name extends SyncOperationName> = never & Name;\n")
		b.WriteString("export type SyncOperationOutcome<Name extends SyncOperationName> = never & Name;\n")
		b.WriteString("export type SyncOperationValue<Name extends SyncOperationName> = never & Name;\n\n")
	}

	if len(entityNames) > 0 {
		quoted := make([]string, len(entityNames))
		for i, name := range entityNames {
			quoted[i] = strconv.Quote(name)
		}
		fmt.Fprintf(&b, "export type SyncEntityName = %s;\n\n", strings.Join(quoted, " | "))
	} else {
		b.WriteString("export type SyncEntityName = string;\n\n")
	}

	metaJSON, _ := json.MarshalIndent(syncMeta, "", "  ")
	b.WriteString("export interface SyncCacheUpdateRule {\n")
	b.WriteString("  readonly target: string;\n")
	b.WriteString("  readonly mode: \"replace\" | \"merge\" | \"upsert_item\" | \"merge_item\" | \"remove_item\";\n")
	b.WriteString("  readonly targetKey?: string;\n")
	b.WriteString("  readonly sourceKey?: string;\n")
	b.WriteString("  readonly listField?: string;\n")
	b.WriteString("  readonly fieldMap?: Readonly<Record<string, string>>;\n")
	b.WriteString("}\n\n")
	b.WriteString("export interface SyncGraphMetadata {\n")
	b.WriteString("  readonly operationEntities: Readonly<Record<string, readonly string[]>>;\n")
	b.WriteString("  readonly entityOperations: Readonly<Record<string, readonly string[]>>;\n")
	b.WriteString("  readonly mutationInvalidates: Readonly<Record<string, readonly string[]>>;\n")
	b.WriteString("  readonly eventInvalidates: Readonly<Record<string, readonly string[]>>;\n")
	b.WriteString("  readonly mutationUpdates: Readonly<Record<string, readonly SyncCacheUpdateRule[]>>;\n")
	b.WriteString("  readonly eventUpdates: Readonly<Record<string, readonly SyncCacheUpdateRule[]>>;\n")
	b.WriteString("  readonly liveEvents: readonly ClientVisibleEventName[];\n")
	b.WriteString("}\n\n")
	fmt.Fprintf(&b, "export const syncMetadata: SyncGraphMetadata = /* @__PURE__ */ Runtime.freezeMetadata(%s as const);\n\n", string(metaJSON))

	b.WriteString(renderTSSyncBody(className, syncClassName))
	return b.String()
}

func buildTSSyncMetadata(bindings, resources []Resource) (tsSyncMetadataSpec, []string) {
	byAddress := make(map[string]Resource, len(resources))
	for _, r := range resources {
		byAddress[r.Address] = r
	}

	// Map operation address -> non-stream_out TS method names in this target.
	allMethods := tsClientMethods(bindings, resources)
	opMethods := map[string][]string{}
	methodOps := map[string]Resource{}
	var methodNames []string

	opsByName := map[string]Resource{}
	for _, r := range resources {
		if r.Kind == "scenery.operation" {
			opsByName[r.Name] = r
		}
	}
	for i, binding := range bindings {
		method := allMethods[i]
		if streamOut, _ := method.descriptor["streamOut"].(bool); streamOut {
			continue
		}
		opRef := refString(binding.Spec["operation"])
		opAddr := resolveResourceRef(binding, opRef, "operation")
		op, ok := byAddress[opAddr]
		if !ok {
			op = opsByName[lastRef(opRef)]
		}
		if op.Address == "" {
			continue
		}
		opMethods[op.Address] = append(opMethods[op.Address], method.name)
		methodOps[method.name] = op
		methodNames = append(methodNames, method.name)
	}
	for addr := range opMethods {
		sort.Strings(opMethods[addr])
	}
	sort.Strings(methodNames)

	operationEntities := map[string][]string{}
	entityOpsSet := map[string]map[string]bool{}
	allEntitySet := map[string]bool{}
	for _, methodName := range methodNames {
		op := methodOps[methodName]
		entities := canonicalStrings(syncStringList(op.Spec["entities"]))
		if len(entities) == 0 {
			continue
		}
		operationEntities[methodName] = entities
		for _, entity := range entities {
			allEntitySet[entity] = true
			if entityOpsSet[entity] == nil {
				entityOpsSet[entity] = map[string]bool{}
			}
			entityOpsSet[entity][methodName] = true
		}
	}

	entityOperations := map[string][]string{}
	for entity, set := range entityOpsSet {
		var ops []string
		for m := range set {
			ops = append(ops, m)
		}
		sort.Strings(ops)
		entityOperations[entity] = ops
	}

	resolveInvalidatedMethods := func(owner Resource, rawOps, rawEntities any) []string {
		targets := map[string]bool{}
		if list, ok := rawOps.([]any); ok {
			for _, item := range list {
				addr := resolveResourceRef(owner, refString(item), "operation")
				for _, m := range opMethods[addr] {
					targets[m] = true
				}
			}
		}
		for _, entity := range syncStringList(rawEntities) {
			allEntitySet[entity] = true
			for _, m := range entityOperations[entity] {
				targets[m] = true
			}
		}
		if len(targets) == 0 {
			return nil
		}
		out := make([]string, 0, len(targets))
		for m := range targets {
			out = append(out, m)
		}
		sort.Strings(out)
		return out
	}

	mutationInvalidates := map[string][]string{}
	mutationUpdates := map[string][]tsSyncUpdateRule{}
	for _, methodName := range methodNames {
		op := methodOps[methodName]
		if inv := resolveInvalidatedMethods(op, op.Spec["invalidates"], op.Spec["invalidates_entities"]); len(inv) > 0 {
			mutationInvalidates[methodName] = inv
		}
		var rules []tsSyncUpdateRule
		for _, update := range namedChildren(op.Spec, "updates") {
			targetAddr := resolveResourceRef(op, refString(update["operation"]), "operation")
			targetMethods := opMethods[targetAddr]
			if len(targetMethods) == 0 {
				continue
			}
			mode := strings.TrimSpace(stringValue(update["mode"]))
			targetKey, sourceKey := splitSyncKey(stringValue(update["key"]))
			listField := strings.TrimSpace(stringValue(update["list_field"]))
			for _, tm := range targetMethods {
				rule := tsSyncUpdateRule{
					Target: tm,
					Mode:   mode,
				}
				if targetKey != "" {
					rule.TargetKey = tsName(targetKey)
					rule.SourceKey = tsName(sourceKey)
				}
				if listField != "" {
					rule.ListField = tsName(listField)
				}
				rules = append(rules, rule)
			}
		}
		if len(rules) > 0 {
			mutationUpdates[methodName] = rules
		}
	}

	eventInvalidates := map[string][]string{}
	eventUpdates := map[string][]tsSyncUpdateRule{}
	liveEventsSet := map[string]bool{}
	for _, r := range resources {
		if r.Kind != "scenery.event" {
			continue
		}
		visible, _ := r.Spec["client_visible"].(bool)
		if !visible {
			continue
		}
		extName := strings.TrimSpace(stringValue(r.Spec["external_name"]))
		if extName == "" {
			extName = r.Address
		}
		if extName == "" {
			continue
		}
		liveEventsSet[extName] = true
		if inv := resolveInvalidatedMethods(r, r.Spec["invalidates"], r.Spec["invalidates_entities"]); len(inv) > 0 {
			eventInvalidates[extName] = inv
		}
		eventUpdatesRaw := namedChildren(r.Spec, "updates")
		if len(eventUpdatesRaw) == 0 {
			continue
		}
		fieldWireMap, fieldMap := eventWireToTSFieldMap(byAddress, r)
		var rules []tsSyncUpdateRule
		for _, update := range eventUpdatesRaw {
			targetAddr := resolveResourceRef(r, refString(update["operation"]), "operation")
			targetMethods := opMethods[targetAddr]
			if len(targetMethods) == 0 {
				continue
			}
			mode := strings.TrimSpace(stringValue(update["mode"]))
			targetKey, sourceKey := splitSyncKey(stringValue(update["key"]))
			listField := strings.TrimSpace(stringValue(update["list_field"]))
			for _, tm := range targetMethods {
				rule := tsSyncUpdateRule{
					Target:   tm,
					Mode:     mode,
					FieldMap: fieldMap,
				}
				if targetKey != "" {
					rule.TargetKey = tsName(targetKey)
					wireKey := fieldWireMap[sourceKey]
					if wireKey == "" {
						wireKey = sourceKey
					}
					rule.SourceKey = wireKey
				}
				if listField != "" {
					rule.ListField = tsName(listField)
				}
				rules = append(rules, rule)
			}
		}
		if len(rules) > 0 {
			eventUpdates[extName] = rules
		}
	}

	liveEvents := make([]string, 0, len(liveEventsSet))
	for name := range liveEventsSet {
		liveEvents = append(liveEvents, name)
	}
	sort.Strings(liveEvents)

	entityNames := make([]string, 0, len(allEntitySet))
	for name := range allEntitySet {
		entityNames = append(entityNames, name)
	}
	sort.Strings(entityNames)

	return tsSyncMetadataSpec{
		OperationEntities:   operationEntities,
		EntityOperations:    entityOperations,
		MutationInvalidates: mutationInvalidates,
		EventInvalidates:    eventInvalidates,
		MutationUpdates:     mutationUpdates,
		EventUpdates:        eventUpdates,
		LiveEvents:          liveEvents,
	}, entityNames
}

func syncStringList(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s := strings.TrimSpace(stringValue(item)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func splitSyncKey(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if left, right, ok := strings.Cut(raw, "="); ok {
		return strings.TrimSpace(left), strings.TrimSpace(right)
	}
	return raw, raw
}

func eventWireToTSFieldMap(byAddress map[string]Resource, event Resource) (fieldToWire map[string]string, wireToTS map[string]string) {
	fieldToWire = map[string]string{}
	wireToTS = map[string]string{}
	rawFields, ok := event.Spec["client_visible_fields"].([]any)
	if !ok || len(rawFields) == 0 {
		return fieldToWire, nil
	}
	payloadExpr := typeExpression(event.Spec["payload"])
	payloadAddr := resolveResourceRef(event, payloadExpr, "record")
	record, exists := byAddress[payloadAddr]
	if !exists || record.Kind != "scenery.record" {
		if kind, name, cut := strings.Cut(strings.TrimSpace(payloadExpr), "."); cut && kind == "record" {
			record = byAddress["app/record/"+name]
		}
	}
	fieldsByName := map[string]map[string]any{}
	if record.Kind == "scenery.record" {
		for _, f := range namedChildren(record.Spec, "field") {
			fieldsByName[stringValue(f["name"])] = f
		}
	}
	for _, item := range rawFields {
		name := strings.TrimSpace(stringValue(item))
		if name == "" {
			continue
		}
		wire := name
		if f, found := fieldsByName[name]; found {
			if explicit := strings.TrimSpace(stringValue(f["wire_name"])); explicit != "" {
				wire = explicit
			}
		}
		fieldToWire[name] = wire
		wireToTS[wire] = tsName(name)
	}
	if len(wireToTS) == 0 {
		return fieldToWire, nil
	}
	return fieldToWire, wireToTS
}

func renderTSSyncBody(clientClassName, syncClassName string) string {
	replacer := strings.NewReplacer(
		"__CLIENT_CLASS__", clientClassName,
		"__SYNC_CLASS__", syncClassName,
	)
	return replacer.Replace(tsSyncRuntimeTemplate + "\n" + tsSyncReactHooksTemplate)
}


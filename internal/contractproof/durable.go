package contractproof

import (
	"fmt"
	"math/big"
	"sort"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/graph"
)

type durableExecInfo struct {
	key             string
	address         string
	externalName    string
	engine          string
	revision        int
	operation       graph.Resource
	inputType       string
	inputModule     string
	idempotencyMode string
	idempotencyKeys []string
}

func checkDurableRollingUpgrade(baseline, current *graph.Manifest) (int, []Finding) {
	baseResources := cp.ResourcesByAddress(baseline)
	currResources := cp.ResourcesByAddress(current)

	baseExecs := collectDurableExecutions(baseline, baseResources)
	currExecs := collectDurableExecutions(current, currResources)

	keys := make([]string, 0, len(baseExecs))
	for k := range baseExecs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var findings []Finding
	for _, key := range keys {
		oldExec := baseExecs[key]
		newExec, exists := currExecs[key]
		if !exists {
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "durable_execution_removed",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    oldExec.address,
				Message:    fmt.Sprintf("durable execution %q (%s) was removed; in-flight queued or running jobs will fail startup reconciliation", oldExec.externalName, oldExec.address),
				Suggestion: "Keep the previous durable execution registered until all in-flight jobs drain, or introduce a new execution alongside it.",
				Details:    map[string]any{"external_name": oldExec.externalName, "baseline_revision": oldExec.revision},
			})
			continue
		}

		if oldExec.engine != newExec.engine {
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "durable_engine_changed",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    newExec.address,
				Message:    fmt.Sprintf("durable execution %q changed engine from %s to %s; in-flight jobs remain in the previous engine", newExec.externalName, oldExec.engine, newExec.engine),
				Suggestion: "Create a new durable execution targeting the new engine while draining the old execution.",
				Details:    map[string]any{"baseline_engine": oldExec.engine, "current_engine": newExec.engine},
			})
		}

		if oldExec.idempotencyMode != newExec.idempotencyMode || strings.Join(oldExec.idempotencyKeys, ",") != strings.Join(newExec.idempotencyKeys, ",") {
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "durable_idempotency_key_changed",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    newExec.address,
				Message:    fmt.Sprintf("durable execution %q changed idempotency key from %s(%s) to %s(%s); in-flight deduplication keys will not match", newExec.externalName, oldExec.idempotencyMode, strings.Join(oldExec.idempotencyKeys, ","), newExec.idempotencyMode, strings.Join(newExec.idempotencyKeys, ",")),
				Suggestion: "Preserve the idempotency key definition on existing durable executions or create a new execution.",
			})
		}

		// Compare wire payload compatibility in both directions relevant to rolling upgrades:
		// 1. New worker must be able to decode payloads enqueued by old pods (backward-compatible).
		// 2. Old worker must be able to decode payloads enqueued by new pods while pods overlap (forward-compatible).
		seenPairs := map[string]bool{}
		var payloadIssues []string
		compareSceneryType(
			oldExec.inputType, oldExec.inputModule, baseResources,
			newExec.inputType, newExec.inputModule, currResources,
			"payload", seenPairs, &payloadIssues,
		)

		switch {
		case newExec.revision < oldExec.revision:
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "durable_revision_regressed",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    newExec.address,
				Message:    fmt.Sprintf("durable execution %q revision decreased from %d to %d", newExec.externalName, oldExec.revision, newExec.revision),
				Suggestion: fmt.Sprintf("Keep revision >= %d.", oldExec.revision),
				Details:    map[string]any{"baseline_revision": oldExec.revision, "current_revision": newExec.revision},
			})
		case newExec.revision > oldExec.revision:
			// Scenery's durable store rejects startup (migration_required) if any active
			// job exists at the previous revision, so bumping revision in-place is not
			// zero-downtime rolling-upgrade safe.
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "durable_revision_mismatch",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    newExec.address,
				Message:    fmt.Sprintf("durable execution %q bumped revision from %d to %d; startup reconciliation fails if active jobs exist at revision %d", newExec.externalName, oldExec.revision, newExec.revision, oldExec.revision),
				Suggestion: "For zero-downtime rolling upgrades, keep the payload backward-compatible at the same revision or introduce a new durable execution name while draining the old one.",
				Details:    map[string]any{"baseline_revision": oldExec.revision, "current_revision": newExec.revision},
			})
		}

		for _, issue := range payloadIssues {
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "durable_payload_incompatible",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    newExec.address,
				Message:    fmt.Sprintf("durable execution %q (revision %d): %s", newExec.externalName, newExec.revision, issue),
				Suggestion: "Make payload changes additive (optional fields with unknown_fields = \"preserve\") or introduce a new durable execution while draining in-flight jobs.",
				Details:    map[string]any{"external_name": newExec.externalName, "revision": newExec.revision},
			})
		}
	}

	// Also check domain events that feed durable subscriptions: an incompatible
	// event payload breaks persisted outbox/event envelopes during rolling upgrade.
	eventFindings := checkDomainEventRollingUpgrade(baseline, baseResources, current, currResources)
	findings = append(findings, eventFindings...)

	return len(baseExecs), findings
}

func collectDurableExecutions(manifest *graph.Manifest, byAddress map[string]graph.Resource) map[string]durableExecInfo {
	out := map[string]durableExecInfo{}
	for _, res := range manifest.Resources {
		if res.Kind != "scenery.execution" || cp.StringValue(res.Spec["mode"]) != "durable" {
			continue
		}
		extName := cp.StringValue(res.Spec["external_name"])
		if extName == "" {
			extName = res.Address
		}
		engine := cp.ResolveResourceRef(res, cp.RefString(res.Spec["engine"]), "execution_engine")
		rev, _ := cp.IntegerValue(res.Spec["revision"])
		opAddr := cp.ResolveResourceRef(res, cp.RefString(res.Spec["operation"]), "operation")
		op := byAddress[opAddr]

		info := durableExecInfo{
			key:          extName,
			address:      res.Address,
			externalName: extName,
			engine:       engine,
			revision:     rev,
			operation:    op,
			inputType:    strings.TrimSpace(cp.TypeExpression(op.Spec["input"])),
			inputModule:  op.Module,
		}
		if idem, ok := op.Spec["idempotency"].(map[string]any); ok {
			info.idempotencyMode = cp.StringValue(idem["mode"])
			if rawKeys, ok := idem["key"].([]any); ok {
				for _, k := range rawKeys {
					info.idempotencyKeys = append(info.idempotencyKeys, strings.TrimSpace(cp.TypeExpression(k)))
				}
			}
		}
		out[info.key] = info
	}
	return out
}

func checkDomainEventRollingUpgrade(baseline *graph.Manifest, baseRes map[string]graph.Resource, current *graph.Manifest, currRes map[string]graph.Resource) []Finding {
	baseEvents := map[string]graph.Resource{}
	for _, r := range baseline.Resources {
		if r.Kind == "scenery.event" {
			name := cp.StringValue(r.Spec["external_name"])
			if name == "" {
				name = r.Address
			}
			baseEvents[name] = r
		}
	}
	currEvents := map[string]graph.Resource{}
	for _, r := range current.Resources {
		if r.Kind == "scenery.event" {
			name := cp.StringValue(r.Spec["external_name"])
			if name == "" {
				name = r.Address
			}
			currEvents[name] = r
		}
	}
	names := make([]string, 0, len(baseEvents))
	for k := range baseEvents {
		names = append(names, k)
	}
	sort.Strings(names)
	var findings []Finding
	for _, name := range names {
		oldEv := baseEvents[name]
		newEv, ok := currEvents[name]
		if !ok {
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "domain_event_removed",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    oldEv.Address,
				Message:    fmt.Sprintf("domain event %q (%s) was removed; in-flight outbox events or subscribers may fail", name, oldEv.Address),
				Suggestion: "Keep the event declared until all pending outbox events and subscribers are drained.",
			})
			continue
		}
		seen := map[string]bool{}
		var issues []string
		compareSceneryType(
			strings.TrimSpace(cp.TypeExpression(oldEv.Spec["payload"])), oldEv.Module, baseRes,
			strings.TrimSpace(cp.TypeExpression(newEv.Spec["payload"])), newEv.Module, currRes,
			"event.payload", seen, &issues,
		)
		for _, issue := range issues {
			findings = append(findings, Finding{
				Category:   "durable",
				Rule:       "domain_event_payload_incompatible",
				Code:       DiagnosticDurablePayload,
				Severity:   "error",
				Subject:    newEv.Address,
				Message:    fmt.Sprintf("domain event %q: %s", name, issue),
				Suggestion: "Keep domain event payload changes additive and backward-compatible.",
			})
		}
	}
	return findings
}

func compareSceneryType(
	oldExpr, oldModule string, oldRes map[string]graph.Resource,
	newExpr, newModule string, newRes map[string]graph.Resource,
	path string, seen map[string]bool, issues *[]string,
) {
	oldExpr = strings.TrimSpace(oldExpr)
	newExpr = strings.TrimSpace(newExpr)
	if oldExpr == "" && newExpr == "" {
		return
	}

	// Unwrap optional(T)
	oldOptInner, oldIsOpt := unwrapType(oldExpr, "optional")
	newOptInner, newIsOpt := unwrapType(newExpr, "optional")
	if oldIsOpt || newIsOpt {
		if oldIsOpt && !newIsOpt {
			*issues = append(*issues, fmt.Sprintf("%s changed from optional(%s) to required %s", path, oldOptInner, newExpr))
			return
		}
		if !oldIsOpt && newIsOpt {
			// Making a required field optional is backward-compatible for new workers reading old payloads,
			// but old workers reading new payloads without the field would fail during a rolling upgrade.
			*issues = append(*issues, fmt.Sprintf("%s changed from required %s to optional(%s); old workers running during a rolling upgrade still require it", path, oldExpr, newOptInner))
			return
		}
		compareSceneryType(oldOptInner, oldModule, oldRes, newOptInner, newModule, newRes, path, seen, issues)
		return
	}

	// Unwrap nullable(T)
	oldNullInner, oldIsNull := unwrapType(oldExpr, "nullable")
	newNullInner, newIsNull := unwrapType(newExpr, "nullable")
	if oldIsNull || newIsNull {
		if oldIsNull && !newIsNull {
			*issues = append(*issues, fmt.Sprintf("%s changed from nullable(%s) to non-nullable %s", path, oldNullInner, newExpr))
			return
		}
		if !oldIsNull && newIsNull {
			*issues = append(*issues, fmt.Sprintf("%s changed from non-nullable %s to nullable(%s); old workers cannot decode null values during rolling upgrade", path, oldExpr, newNullInner))
			return
		}
		compareSceneryType(oldNullInner, oldModule, oldRes, newNullInner, newModule, newRes, path, seen, issues)
		return
	}

	// Container wrappers: list, set, map, tuple
	for _, wrapper := range []string{"list", "set", "map"} {
		oldInner, oldOK := unwrapType(oldExpr, wrapper)
		newInner, newOK := unwrapType(newExpr, wrapper)
		if oldOK || newOK {
			if !oldOK || !newOK {
				*issues = append(*issues, fmt.Sprintf("%s changed type from %s to %s", path, oldExpr, newExpr))
				return
			}
			compareSceneryType(oldInner, oldModule, oldRes, newInner, newModule, newRes, path+"[]", seen, issues)
			return
		}
	}
	if oldArgs, oldOK := unwrapTuple(oldExpr); oldOK {
		newArgs, newOK := unwrapTuple(newExpr)
		if !newOK || len(oldArgs) != len(newArgs) {
			*issues = append(*issues, fmt.Sprintf("%s changed tuple shape from %s to %s", path, oldExpr, newExpr))
			return
		}
		for i := range oldArgs {
			compareSceneryType(oldArgs[i], oldModule, oldRes, newArgs[i], newModule, newRes, fmt.Sprintf("%s[%d]", path, i), seen, issues)
		}
		return
	}

	// Named resources (record, enum, union)
	oldAddr := resolveSceneryTypeAddress(oldModule, oldExpr)
	newAddr := resolveSceneryTypeAddress(newModule, newExpr)
	oldR, oldHasR := oldRes[oldAddr]
	newR, newHasR := newRes[newAddr]
	if oldHasR || newHasR {
		if !oldHasR || !newHasR || oldR.Kind != newR.Kind {
			*issues = append(*issues, fmt.Sprintf("%s changed type from %s to %s", path, oldExpr, newExpr))
			return
		}
		pairKey := oldR.Address + "->" + newR.Address
		if seen[pairKey] {
			return
		}
		seen[pairKey] = true
		switch oldR.Kind {
		case "scenery.record":
			compareSceneryRecord(oldR, oldRes, newR, newRes, path, seen, issues)
		case "scenery.enum":
			compareSceneryEnum(oldR, newR, path, issues)
		case "scenery.union":
			compareSceneryUnion(oldR, oldRes, newR, newRes, path, seen, issues)
		}
		return
	}

	// Primitives / scalars
	if oldExpr != newExpr {
		*issues = append(*issues, fmt.Sprintf("%s changed type from %s to %s", path, oldExpr, newExpr))
	}
}

func compareSceneryRecord(
	oldRec graph.Resource, oldRes map[string]graph.Resource,
	newRec graph.Resource, newRes map[string]graph.Resource,
	path string, seen map[string]bool, issues *[]string,
) {
	oldFields := recordFieldsByWireName(oldRec)
	newFields := recordFieldsByWireName(newRec)

	oldUnknown := defaultStr(cp.StringValue(oldRec.Spec["unknown_fields"]), "reject")
	newUnknown := defaultStr(cp.StringValue(newRec.Spec["unknown_fields"]), "reject")

	// Check every field present in baseline.
	oldNames := sortedMapKeys(oldFields)
	for _, wire := range oldNames {
		oldF := oldFields[wire]
		newF, exists := newFields[wire]
		if !exists {
			if newUnknown != "preserve" {
				*issues = append(*issues, fmt.Sprintf("%s.%s was removed while new record uses unknown_fields = %q; in-flight payloads containing %q will be rejected", path, wire, newUnknown, wire))
			}
			continue
		}
		oldType := strings.TrimSpace(cp.TypeExpression(oldF["type"]))
		newType := strings.TrimSpace(cp.TypeExpression(newF["type"]))
		compareSceneryType(oldType, oldRec.Module, oldRes, newType, newRec.Module, newRes, path+"."+wire, seen, issues)
		compareFieldConstraintsTightening(oldF, newF, path+"."+wire, issues)
	}

	// Check fields added in current.
	newNames := sortedMapKeys(newFields)
	for _, wire := range newNames {
		if _, existed := oldFields[wire]; existed {
			continue
		}
		newF := newFields[wire]
		newType := strings.TrimSpace(cp.TypeExpression(newF["type"]))
		_, isOpt := unwrapType(newType, "optional")
		hasDefault := newF["default"] != nil
		if !isOpt && !hasDefault {
			*issues = append(*issues, fmt.Sprintf("%s.%s is a newly added required field without a default; in-flight payloads omit it and will fail decoding", path, wire))
		} else if oldUnknown != "preserve" {
			*issues = append(*issues, fmt.Sprintf("%s.%s was added while baseline record %s uses unknown_fields = %q; old workers running during a rolling upgrade will reject new payloads carrying %q", path, wire, oldRec.Address, oldUnknown, wire))
		}
	}
}

func compareSceneryEnum(oldEnum, newEnum graph.Resource, path string, issues *[]string) {
	oldVals := enumWireValues(oldEnum)
	newVals := enumWireValues(newEnum)
	oldOpen := oldEnum.Spec["open"] == true
	newOpen := newEnum.Spec["open"] == true

	if oldOpen && !newOpen {
		*issues = append(*issues, fmt.Sprintf("%s changed from open enum to closed enum", path))
	}
	for _, val := range sortedMapKeys(oldVals) {
		if !newVals[val] && !newOpen {
			*issues = append(*issues, fmt.Sprintf("%s removed enum value %q; in-flight jobs carrying %q will fail decoding", path, val, val))
		}
	}
	if !oldOpen {
		for _, val := range sortedMapKeys(newVals) {
			if !oldVals[val] {
				*issues = append(*issues, fmt.Sprintf("%s added enum value %q to closed enum; old workers during rolling upgrade will reject %q", path, val, val))
			}
		}
	}
}

func compareSceneryUnion(
	oldUnion graph.Resource, oldRes map[string]graph.Resource,
	newUnion graph.Resource, newRes map[string]graph.Resource,
	path string, seen map[string]bool, issues *[]string,
) {
	oldDisc := cp.StringValue(oldUnion.Spec["discriminator"])
	newDisc := cp.StringValue(newUnion.Spec["discriminator"])
	if oldDisc != newDisc {
		*issues = append(*issues, fmt.Sprintf("%s changed union discriminator from %q to %q", path, oldDisc, newDisc))
		return
	}
	oldVars := unionVariantsByTag(oldUnion)
	newVars := unionVariantsByTag(newUnion)
	oldOpen := oldUnion.Spec["open"] == true
	newOpen := newUnion.Spec["open"] == true
	if oldOpen && !newOpen {
		*issues = append(*issues, fmt.Sprintf("%s changed from open union to closed union", path))
	}
	for _, tag := range sortedMapKeys(oldVars) {
		newV, ok := newVars[tag]
		if !ok {
			if !newOpen {
				*issues = append(*issues, fmt.Sprintf("%s removed union variant %q", path, tag))
			}
			continue
		}
		compareSceneryType(
			strings.TrimSpace(cp.TypeExpression(oldVars[tag]["type"])), oldUnion.Module, oldRes,
			strings.TrimSpace(cp.TypeExpression(newV["type"])), newUnion.Module, newRes,
			path+"<"+tag+">", seen, issues,
		)
	}
	if !oldOpen {
		for _, tag := range sortedMapKeys(newVars) {
			if _, existed := oldVars[tag]; !existed {
				*issues = append(*issues, fmt.Sprintf("%s added union variant %q to closed union; old workers during rolling upgrade cannot decode it", path, tag))
			}
		}
	}
}

func compareFieldConstraintsTightening(oldF, newF map[string]any, path string, issues *[]string) {
	if newMin, ok := cp.IntegerValue(newF["min_length"]); ok {
		oldMin, hadOld := cp.IntegerValue(oldF["min_length"])
		if !hadOld || newMin > oldMin {
			*issues = append(*issues, fmt.Sprintf("%s tightened min_length to %d", path, newMin))
		}
	}
	if newMax, ok := cp.IntegerValue(newF["max_length"]); ok {
		oldMax, hadOld := cp.IntegerValue(oldF["max_length"])
		if !hadOld || newMax < oldMax {
			*issues = append(*issues, fmt.Sprintf("%s tightened max_length to %d", path, newMax))
		}
	}
	if newMin, ok := cp.IntegerValue(newF["min_items"]); ok {
		oldMin, hadOld := cp.IntegerValue(oldF["min_items"])
		if !hadOld || newMin > oldMin {
			*issues = append(*issues, fmt.Sprintf("%s tightened min_items to %d", path, newMin))
		}
	}
	if newMax, ok := cp.IntegerValue(newF["max_items"]); ok {
		oldMax, hadOld := cp.IntegerValue(oldF["max_items"])
		if !hadOld || newMax < oldMax {
			*issues = append(*issues, fmt.Sprintf("%s tightened max_items to %d", path, newMax))
		}
	}
	if newPat := cp.StringValue(newF["pattern"]); newPat != "" && newPat != cp.StringValue(oldF["pattern"]) {
		*issues = append(*issues, fmt.Sprintf("%s changed pattern constraint to %q", path, newPat))
	}
	if newFmt := cp.StringValue(newF["format"]); newFmt != "" && newFmt != cp.StringValue(oldF["format"]) {
		*issues = append(*issues, fmt.Sprintf("%s changed format constraint to %q", path, newFmt))
	}
	if newMin, ok := parseRat(newF["minimum"]); ok {
		oldMin, hadOld := parseRat(oldF["minimum"])
		if !hadOld || newMin.Cmp(oldMin) > 0 {
			*issues = append(*issues, fmt.Sprintf("%s tightened minimum constraint", path))
		}
	}
	if newMax, ok := parseRat(newF["maximum"]); ok {
		oldMax, hadOld := parseRat(oldF["maximum"])
		if !hadOld || newMax.Cmp(oldMax) < 0 {
			*issues = append(*issues, fmt.Sprintf("%s tightened maximum constraint", path))
		}
	}
}

func recordFieldsByWireName(record graph.Resource) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, f := range cp.NamedChildren(record.Spec, "field") {
		wire := cp.WireName(f, cp.StringValue(f["name"]))
		if wire != "" {
			out[wire] = f
		}
	}
	return out
}

func enumWireValues(enum graph.Resource) map[string]bool {
	out := map[string]bool{}
	for _, item := range cp.NamedChildren(enum.Spec, "value") {
		out[cp.WireName(item, cp.StringValue(item["name"]))] = true
	}
	return out
}

func unionVariantsByTag(union graph.Resource) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, v := range cp.NamedChildren(union.Spec, "variant") {
		tag := cp.WireName(v, cp.StringValue(v["name"]))
		out[tag] = v
	}
	return out
}

func unwrapType(expr, wrapper string) (string, bool) {
	prefix := wrapper + "("
	if !strings.HasPrefix(expr, prefix) || !strings.HasSuffix(expr, ")") {
		return "", false
	}
	inner := strings.TrimSpace(expr[len(prefix) : len(expr)-1])
	return inner, inner != ""
}

func unwrapTuple(expr string) ([]string, bool) {
	inner, ok := unwrapType(expr, "tuple")
	if !ok {
		return nil, false
	}
	var args []string
	depth := 0
	start := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				args = append(args, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	args = append(args, strings.TrimSpace(inner[start:]))
	return args, len(args) > 0
}

func resolveSceneryTypeAddress(module, expr string) string {
	if strings.Contains(expr, "/") {
		return expr
	}
	kind, name, ok := strings.Cut(expr, ".")
	if !ok {
		return ""
	}
	switch kind {
	case "record", "enum", "union":
		return module + "/" + kind + "/" + name
	default:
		return ""
	}
}

func parseRat(v any) (*big.Rat, bool) {
	if v == nil {
		return nil, false
	}
	switch typed := v.(type) {
	case int:
		return big.NewRat(int64(typed), 1), true
	case int64:
		return big.NewRat(typed, 1), true
	case float64:
		return new(big.Rat).SetFloat64(typed), true
	case string:
		r, ok := new(big.Rat).SetString(strings.TrimSpace(typed))
		return r, ok
	case map[string]any:
		if s := cp.StringValue(typed["value"]); s != "" {
			r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
			return r, ok
		}
	}
	return nil, false
}

func defaultStr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

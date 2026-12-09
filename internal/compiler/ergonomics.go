package compiler

import (
	"fmt"
	"strings"

	scenery "scenery.sh/internal/contract"
)

func ergonomicDefaultField(address string) FieldProvenance {
	return FieldProvenance{
		Kind:            "default",
		ProvidedBy:      "scenery.ergonomic-defaults",
		SourceAddress:   address,
		Transformations: []string{"ergonomic_default"},
	}
}

// expandErgonomicServiceAndOperationShorthands lowers authored operation
// shorthands into canonical graph resources before HTTP shorthand expansion runs:
//   - default single-service `operation.service`,
//   - inline `operation.durable { ... }` -> canonical `scenery.execution`,
//   - inline `operation.internal = true` -> canonical internal `scenery.binding` + direct execution,
//   - inline `operation.on { ... }` -> canonical `scenery.subscription` (inheriting event payload as input when omitted),
//   - inline `operation.schedule { ... }` -> canonical `scenery.schedule` (and implicit direct execution),
//   - default omitted `operation.input` to `std.type.unit` when no `on` event supplies it.
func expandErgonomicServiceAndOperationShorthands(resources []Resource) ([]Resource, []Diagnostic) {
	result := append([]Resource(nil), resources...)
	var diagnostics []Diagnostic

	occupied := make(map[string]bool, len(result))
	byAddress := make(map[string]Resource, len(result))
	moduleServices := map[string][]Resource{}
	servicesByAddress := map[string]Resource{}
	eventsByAddress := map[string]Resource{}
	var executionEngines []Resource

	for index := range result {
		res := &result[index]
		occupied[res.Address] = true
		byAddress[res.Address] = *res
		switch res.Kind {
		case "scenery.service":
			moduleServices[res.Module] = append(moduleServices[res.Module], *res)
			servicesByAddress[res.Address] = *res
		case "scenery.event":
			eventsByAddress[res.Address] = *res
		case "scenery.execution-engine":
			executionEngines = append(executionEngines, *res)
		}
	}

	var generated []Resource
	for index := range result {
		op := &result[index]
		if op.Kind != "scenery.operation" {
			continue
		}

		// Default single-service owner before downstream default lowering runs.
		if op.Spec["service"] == nil && len(moduleServices[op.Module]) == 1 {
			owner := moduleServices[op.Module][0]
			op.Spec["service"] = map[string]any{"$ref": "service." + owner.Name}
			setFieldProvenance(&op.Origin, "/spec/service", op.Spec["service"], FieldProvenance{
				Kind:            "default",
				ProvidedBy:      owner.Address,
				SourceAddress:   owner.Address,
				Transformations: []string{"single_service_default"},
			})
		}

		// Extract shorthand children before expanding so they do not linger on the canonical operation.
		rawDurable, hasDurable := op.Spec["durable"].(map[string]any)
		if hasDurable {
			delete(op.Spec, "durable")
		}
		rawOn := extractOnShorthands(op.Spec["on"])
		delete(op.Spec, "on")
		rawSchedules := extractBlockList(op.Spec["schedule"])
		if len(rawSchedules) > 0 {
			delete(op.Spec, "schedule")
		}
		rawEvery, hasEvery := op.Spec["every"]
		if hasEvery {
			delete(op.Spec, "every")
			if len(rawSchedules) > 0 {
				diagnostics = append(diagnostics, resourceDiagnostic(
					"SCN2304",
					fmt.Sprintf("operation %s cannot specify both every shorthand and schedule block", op.Name),
					*op,
				))
			} else {
				rawSchedules = []map[string]any{{"every": rawEvery}}
			}
		}
		internalFlag, _ := op.Spec["internal"].(bool)
		delete(op.Spec, "internal")

		// Inherit operation.input from `on { event = ... }` when omitted, else default to std.type.unit.
		if op.Spec["input"] == nil {
			if inherited := inferInputFromSubscriptions(op, rawOn, eventsByAddress, byAddress); inherited != nil {
				op.Spec["input"] = inherited
				setFieldProvenance(&op.Origin, "/spec/input", inherited, ergonomicDefaultField(op.Address))
			} else {
				op.Spec["input"] = map[string]any{"$ref": "std.type.unit"}
				setFieldProvenance(&op.Origin, "/spec/input", op.Spec["input"], ergonomicDefaultField(op.Address))
			}
		}

		// 1. Inline `durable { ... }` -> canonical durable execution.
		durableExecRef := ""
		if hasDurable {
			execRes, execRef, execDiags := expandOperationDurable(op, rawDurable, executionEngines, occupied)
			diagnostics = append(diagnostics, execDiags...)
			if execRes != nil {
				generated = append(generated, *execRes)
				durableExecRef = execRef
			}
		}

		// If `http` uses durable delivery ("enqueue" / "wait") and omits `execution`, wire it to the inline durable execution.
		if durableExecRef != "" {
			if rawHTTP, ok := op.Spec["http"].(map[string]any); ok && rawHTTP["execution"] == nil {
				delivery := stringValue(rawHTTP["delivery"])
				if delivery == "enqueue" || delivery == "wait" {
					rawHTTP["execution"] = map[string]any{"$ref": durableExecRef}
				}
			}
		}

		ensureDirectExec := func(timeout string) (string, *Resource, *Diagnostic) {
			execName := op.Name + "_direct"
			execAddr := resourceAddress(op.Module, "execution", execName)
			if occupied[execAddr] {
				return "execution." + execName, nil, nil
			}
			if timeout == "" {
				if rawHTTP, ok := op.Spec["http"].(map[string]any); ok {
					timeout = stringValue(rawHTTP["timeout"])
				}
			}
			if timeout == "" {
				if svc, ok := servicesByAddress[resolveResourceRef(*op, refString(op.Spec["service"]), "service")]; ok {
					if defaults, ok := svc.Spec["http_defaults"].(map[string]any); ok {
						timeout = stringValue(defaults["timeout"])
					}
				}
			}
			if timeout == "" {
				timeout = defaultDirectExecutionTimeout
			}
			occupied[execAddr] = true
			res := Resource{
				Address: execAddr,
				Module:  op.Module,
				Kind:    "scenery.execution",
				Name:    execName,
				Spec: map[string]any{
					"operation": map[string]any{"$ref": "operation." + op.Name},
					"mode":      "direct",
					"timeout":   timeout,
				},
				Origin: ergonomicExpansionOrigin(op, "execution."+execName, "direct"),
			}
			return "execution." + execName, &res, nil
		}

		// 2. Inline `internal = true` -> canonical internal binding + direct execution.
		if internalFlag {
			bindingName := op.Name + "_internal"
			bindingAddr := resourceAddress(op.Module, "binding", bindingName)
			if occupied[bindingAddr] {
				diagnostics = append(diagnostics, Diagnostic{
					Code: "SCN1104", Severity: "error",
					Message: "inline internal binding address collides with " + bindingAddr,
					Address: op.Address, Related: []Related{{Address: bindingAddr}},
				})
			} else {
				execRef, directRes, diag := ensureDirectExec("")
				if diag != nil {
					diagnostics = append(diagnostics, *diag)
				}
				if directRes != nil {
					generated = append(generated, *directRes)
				}
				occupied[bindingAddr] = true
				generated = append(generated, Resource{
					Address: bindingAddr,
					Module:  op.Module,
					Kind:    "scenery.binding",
					Name:    bindingName,
					Spec: map[string]any{
						"operation":      map[string]any{"$ref": "operation." + op.Name},
						"execution":      map[string]any{"$ref": execRef},
						"protocol":       "internal",
						"exposure":       "application",
						"delivery":       "call",
						"authentication": map[string]any{"$ref": "std.authentication.inherit"},
						"authorization":  map[string]any{"$ref": "std.authorization.public"},
						"pipeline":       map[string]any{"$ref": "std.pipeline.empty"},
						"internal": map[string]any{
							"visibility": "application",
							"principal":  "inherit",
						},
					},
					Origin: ergonomicExpansionOrigin(op, "binding."+bindingName, "internal"),
				})
			}
		}

		// 3. Inline `on { ... }` -> canonical subscription(s).
		for idx, sub := range rawOn {
			subName := strings.TrimSpace(stringValue(sub["name"]))
			if subName == "" {
				if len(rawOn) == 1 {
					subName = "on_" + op.Name
				} else {
					subName = fmt.Sprintf("on_%s_%d", op.Name, idx+1)
				}
			}
			subAddr := resourceAddress(op.Module, "subscription", subName)
			if occupied[subAddr] {
				diagnostics = append(diagnostics, Diagnostic{
					Code: "SCN1104", Severity: "error",
					Message: "inline subscription address collides with " + subAddr,
					Address: op.Address, Related: []Related{{Address: subAddr}},
				})
				continue
			}
			execVal := sub["execution"]
			if execVal == nil {
				if durableExecRef != "" {
					execVal = map[string]any{"$ref": durableExecRef}
				} else {
					execRef, directRes, _ := ensureDirectExec("")
					if directRes != nil {
						generated = append(generated, *directRes)
					}
					execVal = map[string]any{"$ref": execRef}
				}
			}
			authzVal := sub["authorization"]
			if authzVal == nil {
				authzVal = map[string]any{"$ref": "std.authorization.application"}
			}
			pipelineVal := sub["pipeline"]
			if pipelineVal == nil {
				pipelineVal = map[string]any{"$ref": "std.pipeline.empty"}
			}
			occupied[subAddr] = true
			generated = append(generated, Resource{
				Address: subAddr,
				Module:  op.Module,
				Kind:    "scenery.subscription",
				Name:    subName,
				Spec: map[string]any{
					"event": cloneSemanticValue(sub["event"]),
					"invoke": map[string]any{
						"operation":     map[string]any{"$ref": "operation." + op.Name},
						"execution":     cloneSemanticValue(execVal),
						"authorization": cloneSemanticValue(authzVal),
						"pipeline":      cloneSemanticValue(pipelineVal),
					},
				},
				Origin: ergonomicExpansionOrigin(op, "subscription."+subName, "on"),
			})
		}

		// 4. Inline `schedule { ... }` -> canonical schedule(s).
		for idx, sched := range rawSchedules {
			schedName := strings.TrimSpace(stringValue(sched["name"]))
			if schedName == "" {
				if len(rawSchedules) == 1 {
					schedName = op.Name + "_schedule"
				} else {
					schedName = fmt.Sprintf("%s_schedule_%d", op.Name, idx+1)
				}
			}
			schedAddr := resourceAddress(op.Module, "schedule", schedName)
			if occupied[schedAddr] {
				diagnostics = append(diagnostics, Diagnostic{
					Code: "SCN1104", Severity: "error",
					Message: "inline schedule address collides with " + schedAddr,
					Address: op.Address, Related: []Related{{Address: schedAddr}},
				})
				continue
			}
			execVal := sched["execution"]
			if execVal == nil {
				if durableExecRef != "" {
					execVal = map[string]any{"$ref": durableExecRef}
				} else {
					execRef, directRes, _ := ensureDirectExec(stringValue(sched["timeout"]))
					if directRes != nil {
						generated = append(generated, *directRes)
					}
					execVal = map[string]any{"$ref": execRef}
				}
			}
			identityVal := sched["identity"]
			if identityVal == nil {
				identityVal = map[string]any{"$ref": "std.workload_identity.scheduler"}
			}
			authzVal := sched["authorization"]
			if authzVal == nil {
				authzVal = map[string]any{"$ref": "std.authorization.scheduled"}
			}
			pipelineVal := sched["pipeline"]
			if pipelineVal == nil {
				pipelineVal = map[string]any{"$ref": "std.pipeline.empty"}
			}
			inputVal := sched["input"]
			if inputVal == nil {
				inputVal = map[string]any{}
			}
			overlap := strings.TrimSpace(stringValue(sched["overlap"]))
			if overlap == "" {
				overlap = "skip"
			}
			schedSpec := map[string]any{
				"trigger": map[string]any{"every": cloneSemanticValue(sched["every"])},
				"overlap": overlap,
				"invoke": map[string]any{
					"operation":     map[string]any{"$ref": "operation." + op.Name},
					"execution":     cloneSemanticValue(execVal),
					"identity":      cloneSemanticValue(identityVal),
					"authorization": cloneSemanticValue(authzVal),
					"pipeline":      cloneSemanticValue(pipelineVal),
					"input":         cloneSemanticValue(inputVal),
				},
			}
			if catchup := sched["catchup"]; catchup != nil {
				schedSpec["catchup"] = cloneSemanticValue(catchup)
			}
			occupied[schedAddr] = true
			generated = append(generated, Resource{
				Address: schedAddr,
				Module:  op.Module,
				Kind:    "scenery.schedule",
				Name:    schedName,
				Spec:    schedSpec,
				Origin:  ergonomicExpansionOrigin(op, "schedule."+schedName, "schedule"),
			})
		}
	}

	if len(generated) > 0 {
		result = append(result, generated...)
	}
	return result, diagnostics
}

func expandOperationDurable(op *Resource, raw map[string]any, engines []Resource, occupied map[string]bool) (*Resource, string, []Diagnostic) {
	execName := strings.TrimSpace(stringValue(raw["name"]))
	if execName == "" {
		execName = op.Name + "_durable"
	}
	execAddr := resourceAddress(op.Module, "execution", execName)
	if occupied[execAddr] {
		return nil, "", []Diagnostic{{
			Code: "SCN1104", Severity: "error",
			Message: "inline durable execution address collides with " + execAddr,
			Address: op.Address, Related: []Related{{Address: execAddr}},
		}}
	}

	engineVal := raw["engine"]
	if engineVal == nil && len(engines) == 1 {
		engineRef := engines[0].Address
		if engines[0].Module == "app" || engines[0].Module == op.Module {
			engineRef = "execution_engine." + engines[0].Name
		}
		engineVal = map[string]any{"$ref": engineRef}
	}
	if engineVal == nil {
		return nil, "", []Diagnostic{resourceDiagnostic("SCN2201", "inline durable execution requires engine when application does not declare exactly one execution_engine", *op)}
	}

	timeoutVal := raw["timeout"]
	if timeoutVal == nil {
		timeoutVal = "30s"
	}
	leaseVal := raw["lease"]
	if leaseVal == nil {
		leaseVal = defaultDurableLeaseForTimeout(stringValue(timeoutVal))
	}
	attemptsVal := raw["attempts"]
	if attemptsVal == nil {
		attemptsVal = exactNumericScalar("3")
	}
	revisionVal := raw["revision"]
	if revisionVal == nil {
		revisionVal = exactNumericScalar("1")
	}
	retryVal := raw["retry"]
	if retryVal == nil {
		retryVal = map[string]any{
			"strategy": "exponential",
			"initial":  "1s",
			"factor":   exactNumericScalar("2"),
			"maximum":  "30s",
		}
	}
	retentionVal := raw["retention"]
	if retentionVal == nil {
		retentionVal = map[string]any{
			"success": "1d",
			"failure": "1w",
		}
	}
	spec := map[string]any{
		"operation": map[string]any{"$ref": "operation." + op.Name},
		"mode":      "durable",
		"engine":    cloneSemanticValue(engineVal),
		"revision":  cloneSemanticValue(revisionVal),
		"timeout":   cloneSemanticValue(timeoutVal),
		"lease":     cloneSemanticValue(leaseVal),
		"attempts":  cloneSemanticValue(attemptsVal),
		"retry":     cloneSemanticValue(retryVal),
		"retention": cloneSemanticValue(retentionVal),
	}
	if extName := strings.TrimSpace(stringValue(raw["external_name"])); extName != "" {
		spec["external_name"] = extName
	}
	if dedicated, ok := raw["dedicated_worker"].(bool); ok && dedicated {
		spec["dedicated_worker"] = true
	}
	if concurrency := raw["concurrency"]; concurrency != nil {
		spec["concurrency"] = cloneSemanticValue(concurrency)
	}
	if onFailure := raw["on_failure"]; onFailure != nil {
		spec["on_failure"] = cloneSemanticValue(onFailure)
	}
	if dedupe := raw["deduplication"]; dedupe != nil {
		spec["deduplication"] = cloneSemanticValue(dedupe)
	} else if idemp, ok := op.Spec["idempotency"].(map[string]any); ok && stringValue(idemp["mode"]) == "keyed" {
		spec["deduplication"] = map[string]any{
			"retention": "1d",
			"conflict":  "return_existing",
		}
	}

	occupied[execAddr] = true
	res := &Resource{
		Address: execAddr,
		Module:  op.Module,
		Kind:    "scenery.execution",
		Name:    execName,
		Spec:    spec,
		Origin:  ergonomicExpansionOrigin(op, "execution."+execName, "durable"),
	}
	return res, "execution." + execName, nil
}

func defaultDurableLeaseForTimeout(timeoutStr string) string {
	d, err := scenery.ParseDuration(timeoutStr)
	if err != nil || d.Sign() <= 0 {
		return "15s"
	}
	fifteen, _ := scenery.ParseDuration("15s")
	if d.Cmp(fifteen) < 0 {
		return timeoutStr
	}
	return "15s"
}

func inferInputFromSubscriptions(op *Resource, rawOn []map[string]any, events, byAddress map[string]Resource) any {
	for _, sub := range rawOn {
		eventRef := resolveResourceRef(*op, refString(sub["event"]), "event")
		ev, ok := events[eventRef]
		if !ok || ev.Spec["payload"] == nil {
			continue
		}
		payloadRef := refString(ev.Spec["payload"])
		if payloadRef == "" {
			return cloneSemanticValue(ev.Spec["payload"])
		}
		resolved := resolveResourceRef(ev, payloadRef, "")
		if resolved != "" {
			if _, exists := byAddress[resolved]; !exists {
				// Fall back to app-level shared types (record/enum/union declared in app.scn).
				if kind, name, split := strings.Cut(payloadRef, "."); split && (kind == "record" || kind == "enum" || kind == "union") {
					if appAddr := resourceAddress("app", kind, name); byAddress[appAddr].Address != "" {
						resolved = appAddr
					}
				}
			}
			return map[string]any{"$ref": resolved}
		}
		return cloneSemanticValue(ev.Spec["payload"])
	}
	return nil
}

func extractOnShorthands(raw any) []map[string]any {
	if raw == nil {
		return nil
	}
	if m, ok := raw.(map[string]any); ok {
		if _, hasRef := m["$ref"]; hasRef {
			return []map[string]any{{"event": m}}
		}
	}
	return extractBlockList(raw)
}

func extractBlockList(raw any) []map[string]any {
	switch v := raw.(type) {
	case map[string]any:
		return []map[string]any{v}
	case []any:
		out := make([]map[string]any, 0, len(v))
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func ergonomicExpansionOrigin(op *Resource, output, key string) Origin {
	return Origin{
		Kind:             "expanded",
		SourceID:         op.Origin.SourceID,
		DeclarationRange: op.Origin.DeclarationRange,
		ModuleChain:      append([]string(nil), op.Origin.ModuleChain...),
		ExpansionLineage: []ExpansionStep{{
			Generator:               op.Address,
			GeneratorSchemaRevision: "scenery.operation",
			Key:                     key,
			SourceRange:             op.Origin.DeclarationRange,
			ParentAddress:           op.Address,
			Output:                  output,
		}},
	}
}

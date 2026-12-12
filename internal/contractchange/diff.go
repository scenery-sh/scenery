package contractchange

import (
	"encoding/json"
	"fmt"
	"sort"

	"scenery.sh/internal/graph"
)

// Diff compares two effective manifests and returns every named-type and
// operation change, each annotated with the operations whose wire shape it
// reaches. Output is deterministic.
func Diff(baseline, current *graph.Manifest) []Change {
	base, curr := newManifestIndex(baseline), newManifestIndex(current)
	var changes []Change
	add := func(c Change) {
		c.Operations = []OperationEffect{}
		changes = append(changes, c)
	}
	for _, res := range curr.ordered {
		old, existed := base.byAddress[res.Address]
		switch {
		case isNamedTypeKind(res.Kind) || res.Kind == "scenery.operation":
			if !existed || old.Kind != res.Kind {
				kind := KindTypeAdded
				if res.Kind == "scenery.operation" {
					kind = KindOperationAdded
				}
				add(Change{Kind: kind, Resource: res.Address, ResourceKind: shortKind(res.Kind), Summary: fmt.Sprintf("%s %s was added", shortKind(res.Kind), res.Address)})
				continue
			}
		default:
			continue
		}
		switch res.Kind {
		case "scenery.record":
			diffMembers(old, res, "field", add, diffField)
		case "scenery.enum":
			diffMembers(old, res, "value", add, diffEnumValue)
		case "scenery.union":
			diffMembers(old, res, "variant", add, diffVariant)
		case "scenery.operation":
			diffOperation(old, res, add)
		}
	}
	for _, res := range base.ordered {
		if !isNamedTypeKind(res.Kind) && res.Kind != "scenery.operation" {
			continue
		}
		if now, ok := curr.byAddress[res.Address]; ok && now.Kind == res.Kind {
			continue
		}
		kind := KindTypeRemoved
		if res.Kind == "scenery.operation" {
			kind = KindOperationRemoved
		}
		add(Change{Kind: kind, Resource: res.Address, ResourceKind: shortKind(res.Kind), Summary: fmt.Sprintf("%s %s was removed", shortKind(res.Kind), res.Address)})
	}
	attachOperationEffects(changes, base, curr)
	sort.SliceStable(changes, func(i, j int) bool {
		if changes[i].Resource != changes[j].Resource {
			return changes[i].Resource < changes[j].Resource
		}
		if changes[i].Member != changes[j].Member {
			return changes[i].Member < changes[j].Member
		}
		return changes[i].Kind < changes[j].Kind
	})
	if changes == nil {
		return []Change{}
	}
	return changes
}

type memberDiff func(owner graph.Resource, before, after map[string]any, add func(Change))

func diffMembers(old, now graph.Resource, child string, add func(Change), compare memberDiff) {
	before := map[string]map[string]any{}
	for _, item := range children(old.Spec, child) {
		before[stringField(item, "name")] = item
	}
	seen := map[string]bool{}
	for _, item := range children(now.Spec, child) {
		name := stringField(item, "name")
		seen[name] = true
		compare(now, before[name], item, add)
	}
	for _, item := range children(old.Spec, child) {
		if !seen[stringField(item, "name")] {
			compare(now, item, nil, add)
		}
	}
}

func diffField(owner graph.Resource, before, after map[string]any, add func(Change)) {
	base := Change{Resource: owner.Address, ResourceKind: "record"}
	switch {
	case before == nil:
		base.Kind, base.Member, base.After = KindFieldAdded, stringField(after, "name"), TypeText(after["type"])
		base.Summary = fmt.Sprintf("field %s.%s was added as %s", owner.Name, base.Member, base.After)
		add(base)
		return
	case after == nil:
		base.Kind, base.Member, base.Before = KindFieldRemoved, stringField(before, "name"), TypeText(before["type"])
		base.Summary = fmt.Sprintf("field %s.%s (%s) was removed", owner.Name, base.Member, base.Before)
		add(base)
		return
	}
	base.Member = stringField(after, "name")
	if b, a := TypeText(before["type"]), TypeText(after["type"]); b != a {
		c := base
		c.Kind, c.Before, c.After = KindFieldTypeChanged, b, a
		c.Summary = fmt.Sprintf("field %s.%s changed type %s -> %s", owner.Name, base.Member, b, a)
		add(c)
	}
	if b, a := stringField(before, "wire_name"), stringField(after, "wire_name"); b != a {
		c := base
		c.Kind, c.Before, c.After = KindFieldWireNameChanged, b, a
		c.Summary = fmt.Sprintf("field %s.%s changed wire name %q -> %q", owner.Name, base.Member, b, a)
		add(c)
	}
	if b, a := constraintText(before), constraintText(after); b != a {
		c := base
		c.Kind, c.Before, c.After = KindFieldConstraints, b, a
		c.Summary = fmt.Sprintf("field %s.%s changed constraints %s -> %s", owner.Name, base.Member, b, a)
		add(c)
	}
}

// constraintText canonically encodes every field attribute except its
// identity, type and wire name.
func constraintText(field map[string]any) string {
	rest := map[string]any{}
	for key, value := range field {
		switch key {
		case "name", "type", "wire_name":
		default:
			rest[key] = value
		}
	}
	encoded, _ := json.Marshal(rest) // map keys are sorted by encoding/json
	return string(encoded)
}

func diffEnumValue(owner graph.Resource, before, after map[string]any, add func(Change)) {
	base := Change{Resource: owner.Address, ResourceKind: "enum"}
	switch {
	case before == nil:
		base.Kind, base.Member = KindEnumValueAdded, stringField(after, "name")
		base.Summary = fmt.Sprintf("enum %s gained value %s", owner.Name, base.Member)
		add(base)
	case after == nil:
		base.Kind, base.Member = KindEnumValueRemoved, stringField(before, "name")
		base.Summary = fmt.Sprintf("enum %s lost value %s", owner.Name, base.Member)
		add(base)
	default:
		if b, a := stringField(before, "wire_value"), stringField(after, "wire_value"); b != a {
			base.Kind, base.Member, base.Before, base.After = KindEnumWireValueChanged, stringField(after, "name"), b, a
			base.Summary = fmt.Sprintf("enum %s value %s changed wire value %q -> %q", owner.Name, base.Member, b, a)
			add(base)
		}
	}
}

func diffVariant(owner graph.Resource, before, after map[string]any, add func(Change)) {
	base := Change{Resource: owner.Address, ResourceKind: "union"}
	switch {
	case before == nil:
		base.Kind, base.Member, base.After = KindVariantAdded, stringField(after, "name"), TypeText(after["type"])
		base.Summary = fmt.Sprintf("union %s gained variant %s (%s)", owner.Name, base.Member, base.After)
		add(base)
	case after == nil:
		base.Kind, base.Member, base.Before = KindVariantRemoved, stringField(before, "name"), TypeText(before["type"])
		base.Summary = fmt.Sprintf("union %s lost variant %s", owner.Name, base.Member)
		add(base)
	default:
		if b, a := TypeText(before["type"]), TypeText(after["type"]); b != a {
			base.Kind, base.Member, base.Before, base.After = KindVariantTypeChanged, stringField(after, "name"), b, a
			base.Summary = fmt.Sprintf("union %s variant %s changed type %s -> %s", owner.Name, base.Member, b, a)
			add(base)
		}
	}
}

func diffOperation(old, now graph.Resource, add func(Change)) {
	if b, a := TypeText(old.Spec["input"]), TypeText(now.Spec["input"]); b != a {
		add(Change{Kind: KindOperationInputChanged, Resource: now.Address, ResourceKind: "operation", Before: b, After: a,
			Summary: fmt.Sprintf("operation %s input changed %s -> %s", now.Name, b, a)})
	}
	for _, role := range []string{"result", "error"} {
		before := map[string]string{}
		for _, item := range children(old.Spec, role) {
			before[stringField(item, "name")] = TypeText(item["type"])
		}
		after := map[string]string{}
		for _, item := range children(now.Spec, role) {
			after[stringField(item, "name")] = TypeText(item["type"])
		}
		for _, name := range sortedKeys(after) {
			member := role + "." + name
			b, existed := before[name]
			switch {
			case !existed:
				add(Change{Kind: KindOutcomeAdded, Resource: now.Address, ResourceKind: "operation", Member: member, After: after[name],
					Summary: fmt.Sprintf("operation %s gained %s %s (%s)", now.Name, role, name, after[name])})
			case b != after[name]:
				add(Change{Kind: KindOutcomeTypeChanged, Resource: now.Address, ResourceKind: "operation", Member: member, Before: b, After: after[name],
					Summary: fmt.Sprintf("operation %s %s %s changed type %s -> %s", now.Name, role, name, b, after[name])})
			}
		}
		for _, name := range sortedKeys(before) {
			if _, ok := after[name]; !ok {
				add(Change{Kind: KindOutcomeRemoved, Resource: now.Address, ResourceKind: "operation", Member: role + "." + name, Before: before[name],
					Summary: fmt.Sprintf("operation %s lost %s %s", now.Name, role, name)})
			}
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// attachOperationEffects records, for every type member change, each
// operation root that reaches the changed type and the path it takes.
func attachOperationEffects(changes []Change, base, curr manifestIndex) {
	changed := map[string]bool{}
	for _, c := range changes {
		if c.ResourceKind != "operation" {
			changed[c.Resource] = true
		}
	}
	reach := map[string][]OperationEffect{}
	for _, idx := range []manifestIndex{curr, base} {
		for _, op := range idx.ordered {
			if op.Kind != "scenery.operation" {
				continue
			}
			roots := []OperationEffect{{Operation: op.Address, Role: "input", Path: "input"}}
			rootTypes := []string{TypeText(op.Spec["input"])}
			for _, role := range []string{"result", "error"} {
				for _, item := range children(op.Spec, role) {
					name := stringField(item, "name")
					roots = append(roots, OperationEffect{Operation: op.Address, Role: role, Variant: name, Path: role + "." + name})
					rootTypes = append(rootTypes, TypeText(item["type"]))
				}
			}
			for i, root := range roots {
				idx.walkType(op.Module, rootTypes[i], root.Path, map[string]bool{}, func(addr, path string) {
					if changed[addr] {
						effect := root
						effect.Path = path
						reach[addr] = appendUniqueEffect(reach[addr], effect)
					}
				})
			}
		}
	}
	for i := range changes {
		c := &changes[i]
		if c.ResourceKind == "operation" {
			continue
		}
		for _, effect := range reach[c.Resource] {
			if c.Member != "" && c.ResourceKind == "record" {
				effect.Path += "." + c.Member
			}
			c.Operations = appendUniqueEffect(c.Operations, effect)
		}
		sort.Slice(c.Operations, func(a, b int) bool {
			x, y := c.Operations[a], c.Operations[b]
			if x.Operation != y.Operation {
				return x.Operation < y.Operation
			}
			return x.Path < y.Path
		})
	}
}

func appendUniqueEffect(list []OperationEffect, effect OperationEffect) []OperationEffect {
	for _, existing := range list {
		if existing == effect {
			return list
		}
	}
	return append(list, effect)
}

// walkType visits each named type reachable from expr, reporting its address
// and the wire path that reaches it. Wrapper types add "[]" for collections.
func (idx manifestIndex) walkType(module, expr, path string, visiting map[string]bool, visit func(addr, path string)) {
	head, args := splitTypeExpr(expr)
	if len(args) > 0 {
		suffix := ""
		if head != "optional" {
			suffix = "[]"
		}
		for _, arg := range args {
			idx.walkType(module, arg, path+suffix, visiting, visit)
		}
		return
	}
	res, ok := idx.resolveNamed(module, head)
	if !ok || visiting[res.Address] {
		return
	}
	visit(res.Address, path)
	visiting[res.Address] = true
	defer delete(visiting, res.Address)
	switch res.Kind {
	case "scenery.record":
		for _, field := range children(res.Spec, "field") {
			idx.walkType(res.Module, TypeText(field["type"]), path+"."+stringField(field, "name"), visiting, visit)
		}
	case "scenery.union":
		for _, variant := range children(res.Spec, "variant") {
			idx.walkType(res.Module, TypeText(variant["type"]), path+"<"+stringField(variant, "name")+">", visiting, visit)
		}
	}
}

package contractchange

import (
	"fmt"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	scenery "scenery.sh/internal/contract"
	"scenery.sh/internal/graph"
)

// wireValidator checks a rewritten fixture body against the current effective
// contract with the Host's wire codec (contract.ManifestTypes), so value
// constraints, exact numeric ranges and unknown members are enforced exactly
// as the runtime enforces them.
type wireValidator struct {
	idx   manifestIndex
	types scenery.ManifestTypes
	err   error
}

func newWireValidator(manifest *graph.Manifest, idx manifestIndex) *wireValidator {
	v := &wireValidator{idx: idx}
	v.types, v.err = projectWireTypes(manifest, idx)
	return v
}

// validate normalizes raw as typeExpr written in module and reports the first
// contract violation.
func (v *wireValidator) validate(module, typeExpr string, raw []byte) error {
	if v.err != nil {
		return v.err
	}
	_, err := v.types.Normalize(v.qualify(module, typeExpr), raw)
	return err
}

// projectWireTypes mirrors the Host bundle projection of named types (see
// projectWorkerTypes in cmd/scenery) for one effective manifest.
func projectWireTypes(manifest *graph.Manifest, idx manifestIndex) (scenery.ManifestTypes, error) {
	types := scenery.ManifestTypes{}
	if manifest == nil {
		return types, nil
	}
	v := &wireValidator{idx: idx}
	for _, res := range idx.ordered {
		shape := scenery.ManifestShape{Open: res.Spec["open"] == true}
		switch res.Kind {
		case "scenery.record":
			shape.Kind = "record"
			shape.UnknownFields = stringField(res.Spec, "unknown_fields")
			for _, field := range children(res.Spec, "field") {
				projected := scenery.ManifestField{
					Name:        wireName(field),
					Type:        v.qualify(res.Module, TypeText(field["type"])),
					Constraints: fieldConstraints(field),
				}
				if _, ok := field["default"]; ok {
					wire, err := compiler.StaticFieldDefaultJSON(idx.byAddress, res, field)
					if err != nil {
						return nil, fmt.Errorf("record %s field %s default: %w", res.Address, projected.Name, err)
					}
					projected.Default = wire
				}
				shape.Fields = append(shape.Fields, projected)
			}
		case "scenery.enum":
			shape.Kind = "enum"
			for _, value := range children(res.Spec, "value") {
				shape.Values = append(shape.Values, cp.WireName(value, stringField(value, "name")))
			}
		case "scenery.union":
			shape.Kind = "union"
			shape.Discriminator = stringField(res.Spec, "discriminator")
			shape.Variants = map[string]string{}
			for _, variant := range children(res.Spec, "variant") {
				shape.Variants[cp.WireName(variant, stringField(variant, "name"))] = v.qualify(res.Module, TypeText(variant["type"]))
			}
		default:
			continue
		}
		types[res.Address] = shape
	}
	return types, nil
}

func fieldConstraints(field map[string]any) scenery.ContractConstraints {
	c := scenery.ContractConstraints{
		Pattern: stringField(field, "pattern"), Format: stringField(field, "format"), UniqueItems: field["unique_items"] == true,
	}
	for key, target := range map[string]**int64{
		"min_length": &c.MinLength, "max_length": &c.MaxLength, "min_items": &c.MinItems, "max_items": &c.MaxItems,
	} {
		if value, ok := cp.IntegerValue(field[key]); ok {
			*target = new(int64(value))
		}
	}
	if value := cp.StringValue(field["minimum"]); value != "" {
		c.Minimum = new(value)
	}
	if value := cp.StringValue(field["maximum"]); value != "" {
		c.Maximum = new(value)
	}
	return c
}

// qualify rewrites every named type reference in expr to its full address.
func (v *wireValidator) qualify(module, expr string) string {
	var out strings.Builder
	for index := 0; index < len(expr); {
		start := index
		for index < len(expr) && !strings.ContainsRune("(), \t", rune(expr[index])) {
			index++
		}
		word := expr[start:index]
		if res, ok := v.idx.resolveNamed(module, word); ok && strings.Contains(word, ".") {
			out.WriteString(res.Address)
		} else {
			out.WriteString(word)
		}
		if index < len(expr) {
			out.WriteByte(expr[index])
			index++
		}
	}
	return out.String()
}

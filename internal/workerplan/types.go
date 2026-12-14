package workerplan

import (
	"fmt"
	"strings"

	cp "scenery.sh/internal/clientprojection"
	"scenery.sh/internal/compiler"
	"scenery.sh/internal/contract"
	"scenery.sh/internal/graph"
)

// ProjectTypes builds the named wire shapes used by both the Host and the offline validator.
func ProjectTypes(manifest *graph.Manifest) (contract.ManifestTypes, error) {
	types := make(contract.ManifestTypes)
	resources := cp.ResourcesByAddress(manifest)
	for _, resource := range manifest.Resources {
		shape := contract.ManifestShape{Open: resource.Spec["open"] == true}
		switch resource.Kind {
		case "scenery.record":
			shape.Kind = "record"
			shape.UnknownFields = cp.StringValue(resource.Spec["unknown_fields"])
			for _, field := range cp.NamedChildren(resource.Spec, "field") {
				projected := projectWorkerField(resources, resource, field)
				if _, exists := field["default"]; exists {
					wire, err := compiler.StaticFieldDefaultJSON(resources, resource, field)
					if err != nil {
						return nil, fmt.Errorf("record %s field %s default: %w", resource.Address, projected.Name, err)
					}
					projected.Default = wire
				}
				shape.Fields = append(shape.Fields, projected)
			}
		case "scenery.enum":
			shape.Kind = "enum"
			for _, value := range cp.NamedChildren(resource.Spec, "value") {
				shape.Values = append(shape.Values, cp.WireName(value, cp.StringValue(value["name"])))
			}
		case "scenery.union":
			shape.Kind = "union"
			shape.Discriminator = cp.StringValue(resource.Spec["discriminator"])
			shape.Variants = make(map[string]string)
			for _, variant := range cp.NamedChildren(resource.Spec, "variant") {
				shape.Variants[cp.WireName(variant, cp.StringValue(variant["name"]))] = TypeExpression(resources, resource.Module, variant["type"])
			}
		default:
			continue
		}
		types[resource.Address] = shape
	}
	return types, nil
}

func projectWorkerField(resources map[string]graph.Resource, resource graph.Resource, field map[string]any) contract.ManifestField {
	constraints := contract.ContractConstraints{
		Pattern: cp.StringValue(field["pattern"]), Format: cp.StringValue(field["format"]), UniqueItems: field["unique_items"] == true,
	}
	for key, target := range map[string]**int64{
		"min_length": &constraints.MinLength, "max_length": &constraints.MaxLength,
		"min_items": &constraints.MinItems, "max_items": &constraints.MaxItems,
	} {
		if value, ok := cp.IntegerValue(field[key]); ok {
			*target = new(int64(value))
		}
	}
	if value := cp.StringValue(field["minimum"]); value != "" {
		constraints.Minimum = new(value)
	}
	if value := cp.StringValue(field["maximum"]); value != "" {
		constraints.Maximum = new(value)
	}
	return contract.ManifestField{
		Name: cp.WireName(field, cp.StringValue(field["name"])), Type: TypeExpression(resources, resource.Module, field["type"]),
		Constraints: constraints,
	}
}

// TypeExpression resolves local and cross-module references to manifest addresses.
func TypeExpression(resources map[string]graph.Resource, module string, value any) string {
	expression := cp.TypeExpression(value)
	return qualifyWorkerType(resources, module, expression)
}

func qualifyWorkerType(resources map[string]graph.Resource, module, expression string) string {
	var out strings.Builder
	for index := 0; index < len(expression); {
		start := index
		for index < len(expression) && !strings.ContainsRune("(), \t", rune(expression[index])) {
			index++
		}
		word := expression[start:index]
		kind, name, local := strings.Cut(word, ".")
		if local && (kind == "record" || kind == "enum" || kind == "union") {
			candidate := graph.ResourceAddress(module, kind, name)
			if _, exists := resources[candidate]; !exists {
				if global := graph.ResourceAddress("app", kind, name); resources[global].Address != "" {
					candidate = global
				}
			}
			out.WriteString(candidate)
		} else if parts := strings.Split(word, "."); len(parts) == 4 && parts[0] == "module" && (parts[2] == "record" || parts[2] == "enum" || parts[2] == "union") {
			out.WriteString(graph.ResourceAddress(parts[1], parts[2], parts[3]))
		} else {
			out.WriteString(word)
		}
		if index < len(expression) {
			out.WriteByte(expression[index])
			index++
		}
	}
	return out.String()
}

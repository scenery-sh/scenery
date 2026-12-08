package generate

import (
	"fmt"
	"strings"
)

// ContractFieldSummary describes one resolved record field in the target
// service runtime language so coding agents need not inspect scenerycontract/.
type ContractFieldSummary struct {
	Name       string `json:"name"`
	CodeName   string `json:"code_name"`
	WireName   string `json:"wire_name"`
	Type       string `json:"type"`
	TargetType string `json:"target_type"`
	Required   bool   `json:"required"`
}

// ContractTypeSummary describes an operation input or outcome payload shape in
// both canonical .scn terms and target-runtime code terms.
type ContractTypeSummary struct {
	Name       string                 `json:"name,omitempty"`
	Type       string                 `json:"type"`
	TargetType string                 `json:"target_type"`
	Fields     []ContractFieldSummary `json:"fields,omitempty"`
}

// OutcomeVariantSummary describes one result or error variant constructor in
// the target service runtime language.
type OutcomeVariantSummary struct {
	Kind        string                 `json:"kind"`
	Name        string                 `json:"name"`
	Constructor string                 `json:"constructor"`
	Type        string                 `json:"type"`
	TargetType  string                 `json:"target_type"`
	Fields      []ContractFieldSummary `json:"fields,omitempty"`
}

// OperationContractSummary captures the complete ready-to-implement handler
// contract for one operation in its owning service's runtime language.
type OperationContractSummary struct {
	Runtime   string                  `json:"runtime"`
	Method    string                  `json:"method"`
	Signature string                  `json:"signature"`
	Input     ContractTypeSummary     `json:"input"`
	Outcome   string                  `json:"outcome"`
	Variants  []OutcomeVariantSummary `json:"variants"`
}

// FormatText renders a compact human/LLM-friendly summary of the operation's
// input fields and outcome constructors for diagnostic suggestions.
func (s OperationContractSummary) FormatText() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Contract types (%s):\n", s.Runtime)
	if len(s.Input.Fields) > 0 {
		var parts []string
		for _, f := range s.Input.Fields {
			parts = append(parts, f.CodeName+": "+f.TargetType)
		}
		fmt.Fprintf(&b, "  input %s { %s }\n", s.Input.Name, strings.Join(parts, ", "))
	} else {
		fmt.Fprintf(&b, "  input %s = %s\n", s.Input.Name, s.Input.TargetType)
	}
	for _, v := range s.Variants {
		fmt.Fprintf(&b, "  %s.%s -> %s", v.Kind, v.Name, v.Constructor)
		if len(v.Fields) > 0 {
			var parts []string
			for _, f := range v.Fields {
				parts = append(parts, f.CodeName+": "+f.TargetType)
			}
			fmt.Fprintf(&b, " (%s: { %s })", v.TargetType, strings.Join(parts, ", "))
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// ServiceConstructorSignature returns the exact target-language constructor
// signature for a service across Go, Rust, TypeScript, JavaScript, and Python.
func ServiceConstructorSignature(resources []Resource, service Resource, receiver string) string {
	runtime := defaultString(stringValue(service.Spec["runtime"]), "go")
	constructor := stringValue(specChild(service, "implementation")["constructor"])
	serviceType := goName(service.Name)
	if receiver == "" {
		receiver = "Service"
	}
	switch runtime {
	case "go":
		return goConstructorSignature(constructor, service.Name, receiver)
	case "rust":
		return fmt.Sprintf("pub fn %s(input: scenerycontract::%sConstructorInput) -> sdk::Result<impl scenerycontract::%sService>", rustMethodName(constructor), serviceType, serviceType)
	case "js":
		return fmt.Sprintf("function %s(input /* ConstructorInput */) // returns Service or Promise<Service>", constructor)
	case "ts":
		return fmt.Sprintf("%s(input: ConstructorInput): Service | Promise<Service>", constructor)
	case "python":
		return fmt.Sprintf("def %s(input: ConstructorInput) -> Service | Awaitable[Service]", constructor)
	default:
		return ""
	}
}

// OperationHandlerSignature returns the exact target-language handler method
// signature for an operation across Go, Rust, TypeScript, JavaScript, and Python.
func OperationHandlerSignature(resources []Resource, service, operation Resource, receiver string) string {
	runtime := defaultString(stringValue(service.Spec["runtime"]), "go")
	method := stringValue(specChild(operation, "handler")["method"])
	name := goName(operation.Name)
	streaming := operationUsesHTTPStream(operation, resources)
	streamOut := operationUsesHTTPStreamOut(operation, resources)
	if receiver == "" {
		receiver = "Service"
	}
	switch runtime {
	case "go":
		return goHandlerSignature(method, operation.Name, receiver, streaming, streamOut)
	case "rust":
		return rustOperationSignature(method, name, streaming, streamOut)
	case "python":
		return pythonOperationSignature(method, name, streaming, streamOut)
	case "js":
		output := jsOperationOutput(name, streaming, streamOut)
		return fmt.Sprintf("%q(context /* SDK.Context */, input /* Types.%sInput */) // returns %s or Promise<%s>", method, name, output, output)
	case "ts":
		return jsOperationSignature(method, name, streaming, streamOut)
	default:
		return ""
	}
}

// DescribeOperationContract builds the self-contained handler signature, input
// shape, and outcome variant constructors for operation in its service runtime.
func DescribeOperationContract(resources []Resource, service, operation Resource, receiver string) OperationContractSummary {
	runtime := defaultString(stringValue(service.Spec["runtime"]), "go")
	method := stringValue(specChild(operation, "handler")["method"])
	opName := goName(operation.Name)
	streamOut := operationUsesHTTPStreamOut(operation, resources)
	byAddress := resourcesByAddress(&Manifest{Resources: resources})
	namedTypes := map[string]Resource{}
	for addr, res := range byAddress {
		if isNamedContractType(res) {
			namedTypes[addr] = res
		}
	}

	targetTypeFor := func(value any, module string) string {
		switch runtime {
		case "go":
			t := newGoContractTypeResolver(module, resources).Type(value)
			if target, ok := resolveNamedTypeResource(byAddress, module, value); ok && target.Module == module {
				return "scenerycontract." + goName(target.Name)
			}
			return t
		case "rust":
			return (rustContractProjection{module: module, types: namedTypes}).rustType(value, module)
		case "python":
			return (pythonProjection{module: module, types: namedTypes}).typeExpression(value, module)
		default:
			t := tsType(value)
			if target, ok := resolveNamedTypeResource(byAddress, module, value); ok {
				return "Types." + goName(target.Name)
			}
			return t
		}
	}

	fieldCodeName := func(raw string) string {
		switch runtime {
		case "go":
			return goName(raw)
		case "rust":
			return rustIdent(raw)
		case "python":
			return pythonFieldName(raw)
		default:
			return tsName(raw)
		}
	}

	describeFields := func(value any, module string) []ContractFieldSummary {
		rec, ok := resolveNamedTypeResource(byAddress, module, value)
		if !ok || rec.Kind != "scenery.record" {
			return nil
		}
		rawFields := namedChildren(rec.Spec, "field")
		out := make([]ContractFieldSummary, 0, len(rawFields))
		for _, f := range rawFields {
			fname := stringValue(f["name"])
			out = append(out, ContractFieldSummary{
				Name:       fname,
				CodeName:   fieldCodeName(fname),
				WireName:   wireName(f, fname),
				Type:       typeExpression(f["type"]),
				TargetType: targetTypeFor(f["type"], rec.Module),
				Required:   !isOptionalType(f["type"]) && f["default"] == nil,
			})
		}
		return out
	}

	inputName := opName + "Input"
	switch runtime {
	case "go":
		inputName = "scenerycontract." + opName + "Input"
	case "ts", "js":
		inputName = "Types." + opName + "Input"
	}
	outcomeName := opName + "Outcome"
	switch runtime {
	case "go":
		outcomeName = "scenerycontract." + opName + "Outcome"
	case "ts", "js":
		outcomeName = "Types." + opName + "Outcome"
	}

	summary := OperationContractSummary{
		Runtime:   runtime,
		Method:    method,
		Signature: OperationHandlerSignature(resources, service, operation, receiver),
		Input: ContractTypeSummary{
			Name:       inputName,
			Type:       typeExpression(operation.Spec["input"]),
			TargetType: targetTypeFor(operation.Spec["input"], operation.Module),
			Fields:     describeFields(operation.Spec["input"], operation.Module),
		},
		Outcome:  outcomeName,
		Variants: []OutcomeVariantSummary{},
	}

	wrappers := operationVariantWrappers(opName, operation)
	for _, entry := range wrappers {
		targetType := targetTypeFor(entry.Spec["type"], operation.Module)
		var ctor string
		switch runtime {
		case "go":
			if streamOut && entry.Kind == "result" {
				ctor = "scenerycontract." + entry.WrapperName + "{}"
			} else if entry.Kind == "error" {
				ctor = fmt.Sprintf("scenerycontract.%s{Problem: %s}", entry.WrapperName, targetType)
			} else {
				ctor = fmt.Sprintf("scenerycontract.%s{Value: %s}", entry.WrapperName, targetType)
			}
		case "rust":
			if streamOut && entry.Kind == "result" {
				ctor = fmt.Sprintf("%sOutcome::%s", opName, goName(entry.VariantName))
			} else {
				ctor = fmt.Sprintf("%sOutcome::%s(%s)", opName, goName(entry.VariantName), targetType)
			}
		case "python":
			cls := opName + goName(entry.VariantName)
			if streamOut && entry.Kind == "result" {
				ctor = cls + "()"
			} else if entry.Kind == "error" {
				ctor = fmt.Sprintf("%s(problem=%s)", cls, targetType)
			} else {
				ctor = fmt.Sprintf("%s(value=%s)", cls, targetType)
			}
		default:
			if streamOut && entry.Kind == "result" {
				ctor = fmt.Sprintf(`{ kind: %q, name: %q }`, entry.Kind, entry.VariantName)
			} else if entry.Kind == "error" {
				ctor = fmt.Sprintf(`{ kind: "error", name: %q, problem: %s }`, entry.VariantName, targetType)
			} else {
				ctor = fmt.Sprintf(`{ kind: "result", name: %q, value: %s }`, entry.VariantName, targetType)
			}
		}
		summary.Variants = append(summary.Variants, OutcomeVariantSummary{
			Kind:        entry.Kind,
			Name:        entry.VariantName,
			Constructor: ctor,
			Type:        typeExpression(entry.Spec["type"]),
			TargetType:  targetType,
			Fields:      describeFields(entry.Spec["type"], operation.Module),
		})
	}
	return summary
}

func resolveNamedTypeResource(byAddress map[string]Resource, module string, value any) (Resource, bool) {
	ref := refString(value)
	if ref == "" {
		ref = strings.TrimSpace(typeExpression(value))
	}
	if res, ok := byAddress[ref]; ok && isNamedContractType(res) {
		return res, true
	}
	if parts := strings.Split(ref, "."); len(parts) == 2 && (parts[0] == "record" || parts[0] == "enum" || parts[0] == "union") {
		if res, ok := byAddress[module+"/"+parts[0]+"/"+parts[1]]; ok {
			return res, true
		}
		if res, ok := byAddress["app/"+parts[0]+"/"+parts[1]]; ok {
			return res, true
		}
	} else if len(parts) == 4 && parts[0] == "module" && (parts[2] == "record" || parts[2] == "enum" || parts[2] == "union") {
		if res, ok := byAddress[parts[1]+"/"+parts[2]+"/"+parts[3]]; ok {
			return res, true
		}
	}
	return Resource{}, false
}

// WorkerSignatures describes the source-level ABI enforced by the generated
// adapter, using the same method and type names as the renderer.
func WorkerSignatures(resources []Resource, service Resource) []string {
	runtime := stringValue(service.Spec["runtime"])
	switch runtime {
	case "rust", "js", "ts", "python":
	default:
		return nil
	}
	signatures := []string{ServiceConstructorSignature(resources, service, "Service")}
	for _, operation := range resources {
		if operation.Kind != "scenery.operation" || resolveResourceRef(operation, refString(operation.Spec["service"]), "service") != service.Address {
			continue
		}
		signatures = append(signatures, OperationHandlerSignature(resources, service, operation, "Service"))
	}
	return signatures
}

func rustOperationSignature(method, name string, streaming, streamOut bool) string {
	outcome := name + "Outcome"
	if streaming {
		outcome = "(" + outcome + ", Option<sdk::Stream>)"
	} else if streamOut {
		outcome = "(" + outcome + ", Option<sdk::EventStream<" + name + "Event>>)"
	}
	return fmt.Sprintf("fn %s(&self, ctx: sdk::Context, input: %sInput) -> impl std::future::Future<Output = sdk::Result<%s>> + Send", rustMethodName(method), name, outcome)
}

func jsOperationSignature(method, name string, streaming, streamOut bool) string {
	outcome := jsOperationOutput(name, streaming, streamOut)
	return fmt.Sprintf("%q(context: SDK.Context, input: Types.%sInput): %s | Promise<%s>", method, name, outcome, outcome)
}

func jsOperationOutput(name string, streaming, streamOut bool) string {
	outcome := "Types." + name + "Outcome"
	if streaming {
		outcome += " | SDK.Stream<" + outcome + ">"
	} else if streamOut {
		outcome += " | SDK.EventStream<" + outcome + ", Types." + name + "Event>"
	}
	return outcome
}

func goConstructorSignature(name, service, receiver string) string {
	return fmt.Sprintf("func %s(ctx context.Context, input scenerycontract.%sConstructorInput) (*%s, error)", name, goName(service), receiver)
}

func goHandlerSignature(method, name, receiver string, streaming, streamOut bool) string {
	outcome := "scenerycontract." + goName(name) + "Outcome"
	if streaming {
		outcome += ", scenery.ByteStream"
	} else if streamOut {
		outcome += ", scenerycontract." + goName(name) + "Stream"
	}
	return fmt.Sprintf("func (service *%s) %s(ctx context.Context, input scenerycontract.%sInput) (%s, error)", receiver, method, goName(name), outcome)
}

func expectedSignature(value string) string { return "Expected signature: " + strings.TrimSpace(value) }

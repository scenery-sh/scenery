package generate

import (
	"scenery.sh/internal/compiler"
)

func diagnosticsOf(result *compiler.Result) []compiler.Diagnostic {
	if result == nil {
		return nil
	}
	return result.Diagnostics
}

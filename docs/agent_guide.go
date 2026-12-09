package docs

import _ "embed"

// AgentGuide holds the canonical Scenery guide for coding agents, embedded so
// `scenery help --agent` works offline in any application repository.
//
//go:embed agent-guide.md
var AgentGuide string

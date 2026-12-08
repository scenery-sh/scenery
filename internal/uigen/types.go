// Package uigen renders the optional React client adapter projection of the
// canonical graph. Its caller owns verification, generated-file ownership, and
// publication.
package uigen

import "scenery.sh/internal/graph"

type Resource = graph.Resource
type Manifest = graph.Manifest

// Input is the validated graph and workspace location needed by React adapter
// rendering. Rendering does not compile declarations or mutate the graph.
type Input struct {
	Root     string
	Manifest *graph.Manifest
}

// File is a rendered artifact in memory. The parent generator decides when and
// where to publish it together with the rest of the artifact set.
type File struct {
	Path  string
	Bytes []byte
}

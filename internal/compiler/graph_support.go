package compiler

import graphmodel "scenery.sh/internal/graph"

var (
	walkRefs = graphmodel.WalkReferences

	setFieldProvenance           = graphmodel.SetFieldProvenance
	markExpansionFieldProvenance = graphmodel.MarkExpansionFieldProvenance
	provenanceChildPath          = graphmodel.ProvenanceChildPath
	rebaseFieldProvenance        = graphmodel.RebaseFieldProvenance
	ensureFieldProvenance        = graphmodel.EnsureFieldProvenance
	nearestFieldProvenance       = graphmodel.NearestFieldProvenance
	appendUniqueString           = graphmodel.AppendUniqueString
	contractRevision             = graphmodel.ContractRevision
	contractResourceProjection   = graphmodel.ContractResourceProjection
	revisionHash                 = graphmodel.RevisionHash
	isCanonicalSHA256Digest      = graphmodel.IsCanonicalSHA256Digest
	resourceAddress              = graphmodel.ResourceAddress
	moduleResourceAddress        = graphmodel.ModuleResourceAddress
	kindForBlock                 = graphmodel.KindForBlock
)

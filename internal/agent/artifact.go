package agent

import (
	"encoding/json"
	"maps"
	"os"

	"scenery.sh/internal/machine"
)

const (
	sessionSchemaDescriptor            = `{"identity":"artifact","session":"agent-session","worktree_proxy":"optional-loopback-backend"}`
	routeManifestSchemaDescriptor      = `{"identity":"artifact","manifest":"route-manifest"}`
	portLeaseSchemaDescriptor          = `{"identity":"artifact","lease":"port-lease"}`
	substrateSchemaDescriptor          = `{"identity":"artifact","substrate":"managed-substrate"}`
	agentOwnerSchemaDescriptor         = `{"identity":"artifact","owner":"agent-process-owner"}`
	agentStateSchemaDescriptor         = `{"identity":"artifact","state":"agent-process"}`
	agentRegistrySchemaDescriptor      = `{"identity":"artifact","registry":"sessions-substrates-aliases"}`
	legacyEdgeRegistrySchemaDescriptor = `{"identity":"artifact","registry":"sessions-substrates-aliases","worktree_edge_proxy":true}`
)

func sessionIdentity() machine.ArtifactIdentity {
	return machine.NewArtifactIdentity(SessionKind, sessionSchemaDescriptor)
}
func routeManifestIdentity() machine.ArtifactIdentity {
	return machine.NewArtifactIdentity(RouteManifestKind, routeManifestSchemaDescriptor)
}
func portLeaseIdentity() machine.ArtifactIdentity {
	return machine.NewArtifactIdentity(PortLeaseKind, portLeaseSchemaDescriptor)
}
func substrateIdentity() machine.ArtifactIdentity {
	return machine.NewArtifactIdentity(SubstrateKind, substrateSchemaDescriptor)
}
func agentStateIdentity() machine.ArtifactIdentity {
	return machine.NewArtifactIdentity(AgentStateKind, agentStateSchemaDescriptor)
}
func agentRegistryIdentity() machine.ArtifactIdentity {
	return machine.NewArtifactIdentity(AgentRegistryKind, agentRegistrySchemaDescriptor)
}

func NewRouteManifestIdentity() machine.ArtifactIdentity { return routeManifestIdentity() }
func NewPortLeaseIdentity() machine.ArtifactIdentity     { return portLeaseIdentity() }

// LoadDurableArtifact rebinds unchanged schemas to the current specification.
// Payload values stay intact.
func LoadDurableArtifact(path string, target any, identity *machine.ArtifactIdentity, kind, descriptor string, perm os.FileMode) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	decodeErr := machine.DecodeArtifact(data, target, identity, kind, descriptor, "rerun the state migration")
	if decodeErr == nil {
		return nil
	}
	currentIdentity := machine.NewArtifactIdentity(kind, descriptor)
	var storedIdentity machine.ArtifactIdentity
	if err := json.Unmarshal(data, &storedIdentity); err != nil ||
		storedIdentity.Kind != currentIdentity.Kind ||
		storedIdentity.SchemaRevision != currentIdentity.SchemaRevision ||
		storedIdentity.SpecRevision == currentIdentity.SpecRevision {
		return decodeErr
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	addIdentityFields(fields, currentIdentity)
	current, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	current = append(current, '\n')
	if err := machine.DecodeArtifact(current, target, identity, kind, descriptor, "rerun the state migration"); err != nil {
		return err
	}
	return atomicWriteFile(path, current, perm)
}

func addIdentityFields(fields map[string]json.RawMessage, identity machine.ArtifactIdentity) {
	encodedIdentity, _ := json.Marshal(identity)
	var identityFields map[string]json.RawMessage
	_ = json.Unmarshal(encodedIdentity, &identityFields)
	maps.Copy(fields, identityFields)
}

// migrateLegacyEdgeRegistry converts a persisted registry written under the
// previous worktree_edge_proxy schema to the current registry schema by
// stripping removed edge/domain fields and rebinding the container identity.
// When dropWorktreeProxies is true (machine registry), ephemeral worktree_proxy
// forwarding leases are dropped; when false (worktree registry), any session
// carrying a worktree_proxy is left intact so strict decoding rejects it.
func migrateLegacyEdgeRegistry(data []byte, dropWorktreeProxies bool) ([]byte, bool, error) {
	var storedIdentity machine.ArtifactIdentity
	if err := json.Unmarshal(data, &storedIdentity); err != nil {
		return nil, false, nil
	}
	legacyIdentity := machine.NewArtifactIdentity(AgentRegistryKind, legacyEdgeRegistrySchemaDescriptor)
	if storedIdentity.Kind != AgentRegistryKind || storedIdentity.SchemaRevision != legacyIdentity.SchemaRevision {
		return nil, false, nil
	}
	var legacyTarget struct {
		machine.ArtifactIdentity
		Sessions         json.RawMessage `json:"sessions,omitempty"`
		Substrates       json.RawMessage `json:"substrates,omitempty"`
		CurrentByAppRoot json.RawMessage `json:"current_by_app_root,omitempty"`
	}
	if _, err := machine.PrepareArtifactSpecUpgrade(data, &legacyTarget, &legacyTarget.ArtifactIdentity, AgentRegistryKind, legacyEdgeRegistrySchemaDescriptor); err != nil {
		return nil, false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, false, err
	}
	droppedIDs := map[string]bool{}
	if rawSessions, ok := fields["sessions"]; ok && string(rawSessions) != "null" {
		var sessions []map[string]json.RawMessage
		if err := json.Unmarshal(rawSessions, &sessions); err != nil {
			return nil, false, err
		}
		kept := make([]map[string]json.RawMessage, 0, len(sessions))
		for _, session := range sessions {
			if rawProxy, hasProxy := session["worktree_proxy"]; hasProxy && string(rawProxy) != "null" {
				if dropWorktreeProxies {
					var id string
					if rawID, ok := session["session_id"]; ok && json.Unmarshal(rawID, &id) == nil && id != "" {
						droppedIDs[id] = true
					}
					continue
				}
			} else {
				delete(session, "worktree_proxy")
			}
			delete(session, "domain_host_conflict")
			if rawManifest, ok := session["route_manifest"]; ok && string(rawManifest) != "null" {
				var manifest map[string]json.RawMessage
				if err := json.Unmarshal(rawManifest, &manifest); err != nil {
					return nil, false, err
				}
				delete(manifest, "domain_host")
				delete(manifest, "domain_url")
				encodedManifest, err := json.Marshal(manifest)
				if err != nil {
					return nil, false, err
				}
				session["route_manifest"] = encodedManifest
			}
			kept = append(kept, session)
		}
		encodedSessions, err := json.Marshal(kept)
		if err != nil {
			return nil, false, err
		}
		fields["sessions"] = encodedSessions
	}
	if len(droppedIDs) > 0 {
		if rawCurrent, ok := fields["current_by_app_root"]; ok && string(rawCurrent) != "null" {
			var current map[string]string
			if err := json.Unmarshal(rawCurrent, &current); err != nil {
				return nil, false, err
			}
			for root, id := range current {
				if droppedIDs[id] {
					delete(current, root)
				}
			}
			encodedCurrent, err := json.Marshal(current)
			if err != nil {
				return nil, false, err
			}
			fields["current_by_app_root"] = encodedCurrent
		}
	}
	addIdentityFields(fields, agentRegistryIdentity())
	migrated, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return append(migrated, '\n'), true, nil
}

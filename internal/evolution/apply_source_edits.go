package evolution

// ApplySourceEdits checks each file's digest as it replaces it. On a conflict
// it undoes its own changes and preserves files subsequently edited or removed.
// validate runs after staging, while the change transaction owns the workspace.
func ApplySourceEdits(root string, edits []SourceEdit, validate func() error) error {
	_, finalize, err := commitPlannedEditsChecked(root, edits, validate)
	if err != nil {
		return err
	}
	finalize()
	return nil
}

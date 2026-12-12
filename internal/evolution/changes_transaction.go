package evolution

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"scenery.sh/internal/scn"
	"scenery.sh/internal/workspacetx"
)

type SourceEdit struct {
	Path         string `json:"path"`
	BeforeDigest string `json:"before_digest"`
	After        []byte `json:"after"`
	BeforeExists bool   `json:"before_exists"`
	AfterExists  bool   `json:"after_exists"`
	Mode         uint32 `json:"mode,omitempty"`
}

func byteDigest(value []byte) string {
	sum := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func confinedPath(root, relative string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(relative))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escape")
	}
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(absoluteRoot, clean)
	current := absoluteRoot
	parts := strings.Split(clean, string(filepath.Separator))
	for _, part := range parts[:max(0, len(parts)-1)] {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("path escape through symlink: %s", relative)
		}
	}
	return target, nil
}

func validateSourceEdit(root string, edit SourceEdit) error {
	path, err := confinedPath(root, edit.Path)
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if (err == nil) != edit.BeforeExists {
		return fmt.Errorf("revision_conflict: %s existence changed", edit.Path)
	}
	if !edit.BeforeExists {
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("planned target is not a regular file: %s", edit.Path)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if byteDigest(before) != edit.BeforeDigest {
		return fmt.Errorf("revision_conflict: %s changed", edit.Path)
	}
	return nil
}

func commitPlannedEdits(root string, edits []SourceEdit) (rollback func(), finalize func(), err error) {
	return commitPlannedEditsChecked(root, edits, nil)
}

func commitPlannedEditsChecked(root string, edits []SourceEdit, validate func() error) (rollback func(), finalize func(), err error) {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, nil, err
	}
	if err := workspacetx.RecoverOrReject(absoluteRoot, workspacetx.NormalRead); err != nil {
		return nil, nil, err
	}
	transactionRoot := filepath.Join(absoluteRoot, ".scenery", "transactions")
	if err := os.MkdirAll(transactionRoot, 0o755); err != nil {
		return nil, nil, err
	}
	if err := scn.RejectPathSymlinks(absoluteRoot, transactionRoot); err != nil {
		return nil, nil, err
	}
	identity := byteDigest([]byte(fmt.Sprintf("%d\x00%d\x00%v", os.Getpid(), time.Now().UnixNano(), edits)))
	identity = strings.TrimPrefix(identity, "sha256:")[:24]
	transactionDir := filepath.Join(transactionRoot, "change-"+identity)
	lockPath := filepath.Join(transactionRoot, "change.lock")
	journalPath := filepath.Join(transactionRoot, "change-apply.json")
	lock, journal := workspacetx.NewArtifacts(transactionDir, "")
	lockBytes, _ := json.Marshal(lock)
	lockFile, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("failed_precondition: workspace change transaction is active: %w", err)
	}
	lockOwned := true
	releaseLock := func() {
		if lockOwned {
			_ = os.Remove(lockPath)
			lockOwned = false
		}
	}
	if _, err = lockFile.Write(append(lockBytes, '\n')); err == nil {
		err = lockFile.Sync()
	}
	closeErr := lockFile.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		releaseLock()
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Join(transactionDir, "staged"), 0o700); err != nil {
		releaseLock()
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Join(transactionDir, "backups"), 0o700); err != nil {
		_ = os.RemoveAll(transactionDir)
		releaseLock()
		return nil, nil, err
	}
	ordered := append([]SourceEdit(nil), edits...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	for index, edit := range ordered {
		if err := validateSourceEdit(absoluteRoot, edit); err != nil {
			_ = os.RemoveAll(transactionDir)
			releaseLock()
			return nil, nil, err
		}
		stage := filepath.Join(transactionDir, "staged", fmt.Sprintf("%06d", index))
		backup := filepath.Join(transactionDir, "backups", fmt.Sprintf("%06d", index))
		if edit.AfterExists {
			mode := os.FileMode(edit.Mode).Perm()
			if mode == 0 {
				mode = 0o644
			}
			if writeErr := writeSyncedFile(stage, edit.After, mode); writeErr != nil {
				_ = os.RemoveAll(transactionDir)
				releaseLock()
				return nil, nil, writeErr
			}
		}
		journal.Entries = append(journal.Entries, workspacetx.Entry{
			Path: edit.Path, Stage: stage, Backup: backup, BeforeDigest: edit.BeforeDigest,
			AfterDigest: byteDigest(edit.After), BeforeExists: edit.BeforeExists, AfterExists: edit.AfterExists,
		})
	}
	if err := writeSyncedJSON(journalPath, journal, 0o600); err != nil {
		_ = os.RemoveAll(transactionDir)
		releaseLock()
		return nil, nil, err
	}
	finalize = func() {
		_ = os.Remove(journalPath)
		_ = os.RemoveAll(transactionDir)
		releaseLock()
	}
	// Staging and syncing a large batch can take time. Revalidate under
	// the owner lock after the last sync and before publishing any file.
	// No backup exists yet, so a conflict only discards our staged data.
	if validate != nil {
		if err := validate(); err != nil {
			finalize()
			return nil, nil, err
		}
	}
	for _, edit := range ordered {
		if err := validateSourceEdit(absoluteRoot, edit); err != nil {
			finalize()
			return nil, nil, err
		}
	}
	rollback, err = publishSourceEdits(absoluteRoot, journal.Entries, finalize)
	if err != nil {
		return nil, nil, err
	}
	return rollback, finalize, nil
}

// The live owner knows exactly which entries it installed. Undo only those
// entries and leave subsequent editor saves alone. Crash recovery has no
// such knowledge and still uses the strict on-disk journal.
func publishSourceEdits(root string, entries []workspacetx.Entry, finalize func()) (func(), error) {
	undo := func(published []workspacetx.Entry) error {
		var failures error
		for _, e := range slices.Backward(published) {
			// A conflict in reverse means the editor now owns this path.
			_, err := exchangeSourceFile(root, workspacetx.Entry{
				Path: e.Path, BeforeExists: e.AfterExists, BeforeDigest: e.AfterDigest,
				AfterExists: e.BeforeExists, Stage: e.Backup, Backup: e.Stage + ".rollback",
			})
			failures = errors.Join(failures, err)
		}
		return failures
	}
	for i, entry := range entries {
		applied, err := exchangeSourceFile(root, entry)
		if applied {
			continue
		}
		if failure := errors.Join(err, undo(entries[:i])); failure != nil {
			return nil, fmt.Errorf("transaction recovery requires attention: %w", failure)
		}
		finalize()
		return nil, fmt.Errorf("revision_conflict: %s changed during publication", entry.Path)
	}
	return func() {
		if undo(entries) == nil {
			finalize()
		}
	}, nil
}

// exchangeSourceFile returns false without an error on an external edit.
// Check the displaced file itself and always install exclusively, in either
// direction, so a save racing the exchange is never overwritten.
func exchangeSourceFile(root string, entry workspacetx.Entry) (bool, error) {
	path, err := confinedPath(root, entry.Path)
	if err != nil {
		return false, err
	}
	if entry.BeforeExists {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if err := os.Rename(path, entry.Backup); err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		original, err := os.ReadFile(entry.Backup)
		if err != nil || byteDigest(original) != entry.BeforeDigest {
			if restore := os.Link(entry.Backup, path); restore != nil && !os.IsExist(restore) {
				return false, errors.Join(err, restore)
			}
			return false, err
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if entry.AfterExists {
		if err := os.Link(entry.Stage, path); err != nil {
			if os.IsExist(err) {
				return false, nil
			}
			if entry.BeforeExists {
				err = errors.Join(err, os.Link(entry.Backup, path))
			}
			return false, err
		}
	}
	return true, nil
}

func writeSyncedFile(path string, data []byte, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	return err
}

func writeSyncedJSON(path string, value any, mode os.FileMode) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	temporary := path + ".tmp"
	_ = os.Remove(temporary)
	if err := writeSyncedFile(temporary, append(encoded, '\n'), mode); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	err = directory.Sync()
	closeErr := directory.Close()
	if err == nil {
		err = closeErr
	}
	return err
}

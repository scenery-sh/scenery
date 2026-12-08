package tscheck

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestClassifyGeneratedAndApplicationDiagnosticsInProcess(t *testing.T) {
	t.Parallel()

	generated := classifyCheckFailure([]byte("/tmp/.scenery-tscheck-test/react/orders.generated.tsx(1,1): error TS2322"), errors.New("exit status 1"))
	if generated.Code != "SCN6320" || generated.Classification != "incompatible declared override" {
		t.Fatalf("generated diagnostic = %#v", generated)
	}
	application := classifyCheckFailure([]byte("/app/components/broken.tsx(1,1): error TS2304"), errors.New("exit status 1"))
	if application.Code != "SCN6321" || application.Classification != "unrelated application error" {
		t.Fatalf("application diagnostic = %#v", application)
	}
	withoutOutput := classifyCheckFailure(nil, errors.New("signal: killed"))
	if withoutOutput.Output != "signal: killed" {
		t.Fatalf("empty-output diagnostic = %#v", withoutOutput)
	}
}

func TestCheckRequiresNodeModulesBeforeStartingChecker(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "tsconfig.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Check(context.Background(), "/missing", root, filepath.Join(root, "generated"), "tsconfig.json", nil)
	classified := &Error{}
	ok := errors.As(err, &classified)
	if !ok || classified.Code != "SCN6322" {
		t.Fatalf("readiness diagnostic = %#v", err)
	}
}

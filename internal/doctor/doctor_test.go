package doctor

import (
	"testing"
	"time"
)

func TestParseGoToolchainVersion(t *testing.T) {
	cases := []struct {
		output string
		want   string
		ok     bool
	}{
		{"go version go1.27.0 darwin/arm64", "go1.27", true},
		{"go version go1.27 linux/amd64", "go1.27", true},
		{"go version go1.26.3 darwin/arm64", "go1.26.3", true},
		{"go version devel +abcdef", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := parseGoToolchainVersion(tc.output)
		if ok != tc.ok {
			t.Fatalf("parseGoToolchainVersion(%q) ok = %v, want %v", tc.output, ok, tc.ok)
		}
		if ok && got.String() != tc.want {
			t.Fatalf("parseGoToolchainVersion(%q) = %s, want %s", tc.output, got.String(), tc.want)
		}
	}
}

func TestGoVersionCompare(t *testing.T) {
	minimum := goVersion{Major: minGoMajor, Minor: minGoMinor}
	if v := (goVersion{Major: 1, Minor: 26, Patch: 9}); v.compare(minimum) >= 0 {
		t.Fatalf("go1.26.9 should be below the minimum")
	}
	if v := (goVersion{Major: 1, Minor: 27}); v.compare(minimum) != 0 {
		t.Fatalf("go1.27 should equal the minimum")
	}
	if v := (goVersion{Major: 1, Minor: 28, Patch: 1}); v.compare(minimum) <= 0 {
		t.Fatalf("go1.28.1 should be above the minimum")
	}
}

func TestFirstExecutionCheckWarnsOnlyAboutANoticeableFirstStart(t *testing.T) {
	quick := FirstExecutionCheck(FirstExecutionInfo{First: 40 * time.Millisecond, Repeat: 30 * time.Millisecond}, nil)
	if quick.Status != StatusOK || quick.SuggestedAction != "" || quick.Observed["extra_ms"] != int64(10) {
		t.Fatalf("quick first execution = %#v", quick)
	}
	slow := FirstExecutionCheck(FirstExecutionInfo{First: 520 * time.Millisecond, Repeat: 20 * time.Millisecond}, nil)
	if slow.Status != StatusWarn || slow.Severity != SeverityOptional || slow.SuggestedAction == "" || slow.Observed["extra_ms"] != int64(500) {
		t.Fatalf("slow first execution = %#v", slow)
	}
	// A faster first start is noise, never a negative penalty.
	if noisy := FirstExecutionCheck(FirstExecutionInfo{First: 20 * time.Millisecond, Repeat: 30 * time.Millisecond}, nil); noisy.Status != StatusOK || noisy.Observed["extra_ms"] != int64(0) {
		t.Fatalf("noisy first execution = %#v", noisy)
	}
	if skipped := FirstExecutionCheck(FirstExecutionInfo{}, errFirstExecutionUnsupported); skipped.Status != StatusSkipped || skipped.Observed != nil {
		t.Fatalf("unmeasured first execution = %#v", skipped)
	}
}

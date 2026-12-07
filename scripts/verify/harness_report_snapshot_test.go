package main

import (
	"testing"
)

func TestReportSnapshotReadObservation(t *testing.T) {
	t.Parallel()
	want := harnessReportDescriptor{Path: "/owned", Size: 100, Inode: "17", Device: "2"}
	valid := want
	valid.FD, valid.Offset, valid.Mode = "4", 50, "read"
	for name, change := range map[string]func(*harnessReportDescriptor){
		"interior":     func(*harnessReportDescriptor) {},
		"zero":         func(r *harnessReportDescriptor) { r.Offset = 0 },
		"endpoint":     func(r *harnessReportDescriptor) { r.Offset = 100 },
		"beyond":       func(r *harnessReportDescriptor) { r.Offset = 101 },
		"negative":     func(r *harnessReportDescriptor) { r.Offset = -1 },
		"writer":       func(r *harnessReportDescriptor) { r.Mode = "write" },
		"unknown-mode": func(r *harnessReportDescriptor) { r.Mode = "" },
		"wrong-inode":  func(r *harnessReportDescriptor) { r.Inode = "18" },
		"wrong-device": func(r *harnessReportDescriptor) { r.Device = "3" },
		"wrong-path":   func(r *harnessReportDescriptor) { r.Path = "/other" },
		"wrong-size":   func(r *harnessReportDescriptor) { r.Size = 101 },
	} {
		t.Run(name, func(t *testing.T) {
			row := valid
			change(&row)
			if err := validateHarnessReportRead([]harnessReportDescriptor{row}, []harnessReportDescriptor{want}); (err == nil) != (name == "interior") {
				t.Fatalf("observation %+v: %v", row, err)
			}
		})
	}
	for _, rows := range [][]harnessReportDescriptor{nil, {valid, valid}} {
		if validateHarnessReportRead(rows, []harnessReportDescriptor{want}) == nil {
			t.Fatal("missing/duplicate accepted")
		}
	}
	second := want
	second.Path, second.Inode = "/second", "18"
	row := second
	row.FD, row.Mode = "5", "read"
	first := valid
	first.Offset = 100
	if err := validateHarnessReportRead([]harnessReportDescriptor{first, row}, []harnessReportDescriptor{want, second}); err != nil {
		t.Fatalf("captured segment stream with unread suffix: %v", err)
	}
	row.FD = first.FD
	if validateHarnessReportRead([]harnessReportDescriptor{first, row}, []harnessReportDescriptor{want, second}) == nil {
		t.Fatal("duplicate descriptor accepted")
	}
}

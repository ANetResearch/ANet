package main

import (
	"os"
	"path/filepath"
	"testing"
)

// anet doctor reports a missed roster key transition from hubs.json (rev 4).
func TestDoctorReportsRosterKeyTransitionMissed(t *testing.T) {
	for _, c := range []struct {
		file, status string
		row          bool
	}{
		{"", "", false},
		{`{"format":"anet-hubs/1","epoch":1,"key_void":true}`, stWarn, true},
		{`{"format":"anet-hubs/1","epoch":1,"provisional":true}`, stInfo, true},
		{`{"format":"anet-hubs/1","epoch":1}`, stOK, true},
		{`{"format":"other"}`, stWarn, true},
	} {
		dir := t.TempDir()
		if c.file != "" {
			if err := os.WriteFile(filepath.Join(dir, "hubs.json"), []byte(c.file), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		var got []string
		rosterCheck(func(id, status, detail, hint string) {
			if id != "node.roster" {
				t.Fatalf("id %s", id)
			}
			got = append(got, status)
			if c.status == stWarn && c.file != `{"format":"other"}` && hint != "anet update" {
				t.Errorf("hint %q", hint)
			}
		}, dir)
		if (len(got) == 1) != c.row || c.row && got[0] != c.status {
			t.Errorf("%s: rows %v, want %v", c.file, got, c.status)
		}
	}
}

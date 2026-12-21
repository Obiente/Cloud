package docker

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestStaleStorageProbeIDsSelectsOnlyOldProbes(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	output := strings.Join([]string{
		"aaa\tobiente-storage-1908018b\t2026-12-21 10:07:19 +0000 UTC\tcreated",
		"bbb\tobiente-storage-fresh\t2026-12-21 11:55:00 +0000 UTC\tcreated",
		"ccc\tdeploy-deploy-1762619244-default.1.o4wu\t2026-12-01 10:00:00 +0000 UTC\trunning",
		"ddd\tobiente-storage-badtime\tnot a timestamp\texited",
		"eee\tobiente-storage-old\t2026-12-17 03:00:00 +0000 UTC\texited\r",
		// Still measuring: older than the idle limit, younger than the running one.
		"fff\tobiente-storage-measuring\t2026-12-21 11:20:00 +0000 UTC\trunning",
		// Left running by a measurement that timed out during a stall.
		"ggg\tobiente-storage-stuck\t2026-12-21 09:30:00 +0000 UTC\trunning",
		"hhh\tobiente-storage-nostate\t2026-12-17 03:00:00 +0000 UTC",
		"",
	}, "\n")

	got := staleStorageProbeIDs(output, now, 15*time.Minute, time.Hour)
	want := []string{"aaa", "eee", "ggg"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stale probes = %v, want %v", got, want)
	}
}

func TestStorageProbeIsLabelledForCleanup(t *testing.T) {
	args, err := storageProbeArgs(storageProbePrefix+"x", storageMount{"volume", "data"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(args, " "), "--label "+storageProbeLabel) {
		t.Fatalf("probe container is not labelled: %v", args)
	}
}

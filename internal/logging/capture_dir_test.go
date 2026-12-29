package logging

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoveOrphanedCapturesKeepsLiveOnes(t *testing.T) {
	logsDir := t.TempDir()
	live, errSource := NewFileBodySourceInDir(logsDir, "request-body")
	if errSource != nil {
		t.Fatal(errSource)
	}
	if errAppend := live.AppendBytes([]byte("still needed")); errAppend != nil {
		t.Fatal(errAppend)
	}
	old := time.Now().Add(-2 * unlockedCaptureAge)
	for name, modified := range map[string]time.Time{
		captureRunPrefix + "dead":          time.Now(), // Nobody holds its lock.
		capturePartsPrefix + "body-old":    old,
		capturePartsPrefix + "body-recent": time.Now(), // An older version may still use it.
		"something-else":                   old,
	} {
		dir := filepath.Join(logsDir, name)
		if errMkdir := os.MkdirAll(filepath.Join(dir, "inner"), 0o700); errMkdir != nil {
			t.Fatal(errMkdir)
		}
		if errTimes := os.Chtimes(dir, modified, modified); errTimes != nil {
			t.Fatal(errTimes)
		}
	}

	for name, modified := range map[string]time.Time{
		"request-body-old.tmp": time.Now().Add(-2 * looseBodyAge), "response-body-recent.tmp": time.Now(), "main.log": old,
	} {
		path := filepath.Join(logsDir, name)
		if errWrite := errors.Join(os.WriteFile(path, nil, 0o600), os.Chtimes(path, modified, modified)); errWrite != nil {
			t.Fatal(errWrite)
		}
	}

	if !removeOrphanedCaptures(logsDir) {
		t.Error("the recent capture needs another look later")
	}
	for name, want := range map[string]bool{
		captureRunPrefix + "dead": false, capturePartsPrefix + "body-old": false,
		capturePartsPrefix + "body-recent": true, "something-else": true,
		"request-body-old.tmp": false, "response-body-recent.tmp": true, "main.log": true,
	} {
		if _, errStat := os.Stat(filepath.Join(logsDir, name)); (errStat == nil) != want {
			t.Errorf("%s: kept = %v, want %v", name, errStat == nil, want)
		}
	}
	if data, errBytes := live.Bytes(); errBytes != nil || string(data) != "still needed" {
		t.Fatalf("live capture = %q, err = %v", data, errBytes)
	}
	if errCleanup := live.Cleanup(); errCleanup != nil {
		t.Fatal(errCleanup)
	}
	if left, errGlob := filepath.Glob(filepath.Join(logsDir, captureRunPrefix+"*")); errGlob != nil || len(left) != 0 {
		t.Fatalf("an idle process leaves %v", left)
	}
}

func TestCapturesShareADiskLimit(t *testing.T) {
	first, errFirst := NewFileBodySourceInDir(t.TempDir(), "a")
	second, errSecond := NewFileBodySourceInDir(t.TempDir(), "b")
	if errSource := errors.Join(errFirst, errSecond); errSource != nil {
		t.Fatal(errSource)
	}
	defer func() { _ = second.Cleanup() }()
	if errReserve := first.Reserve(maxCaptureBytes - captureBytes.Load() - 2); errReserve != nil {
		t.Fatal(errReserve)
	}
	if errAppend := second.AppendBytes([]byte("abc")); !errors.Is(errAppend, ErrCaptureLimit) {
		t.Fatalf("append beyond the limit: %v", errAppend)
	}
	if errAppend := second.AppendBytes([]byte("ab")); errAppend != nil {
		t.Fatalf("append within the limit: %v", errAppend)
	}
	if errCleanup := first.Cleanup(); errCleanup != nil {
		t.Fatal(errCleanup)
	}
	if errAppend := second.AppendBytes([]byte("abc")); errAppend != nil {
		t.Fatalf("cleanup must give the space back: %v", errAppend)
	}
}

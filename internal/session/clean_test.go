package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAPodDoesNotStartOnWhatTheSessionBeforeLeft(t *testing.T) {
	root := t.TempDir()
	empty, used := filepath.Join(root, "empty"), filepath.Join(root, "used")
	for _, d := range []string{empty, filepath.Join(used, "left")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := CheckEmpty([]string{empty}); err != nil {
		t.Errorf("an empty directory: %v", err)
	}
	if CheckEmpty([]string{empty, filepath.Join(root, "none")}) == nil { // a name written wrong would hide a directory
		t.Error("a directory that is not there was taken for empty")
	}
	if CheckEmpty([]string{empty, used}) == nil {
		t.Error("a directory with something in it was taken for empty")
	}
	for _, d := range []string{"/", "", "tmp", "/tmp/.."} {
		if CheckEmpty([]string{d}) == nil {
			t.Errorf("%q was taken", d)
		}
	}
}

func TestTheMarkOfTheClaimKeepsTheNextPodOut(t *testing.T) {
	dir := t.TempDir()
	if err := MarkClaimed(dir); err != nil {
		t.Fatal(err)
	}
	if CheckEmpty([]string{dir}) == nil {
		t.Error("a pod would start where one has been claimed")
	}
	if MarkClaimed(dir) == nil {
		t.Error("the mark was left twice")
	}
	if MarkClaimed(filepath.Join(dir, "none")) == nil {
		t.Error("no mark and no error")
	}
}

package web

import (
	"io/fs"
	"testing"
)

func TestDistFSReadable(t *testing.T) {
	sub, err := DistFS()
	if err != nil {
		t.Fatalf("DistFS: %v", err)
	}
	if _, err := fs.Stat(sub, ".gitkeep"); err != nil {
		t.Fatalf("expected .gitkeep placeholder in embedded dist FS: %v", err)
	}
}

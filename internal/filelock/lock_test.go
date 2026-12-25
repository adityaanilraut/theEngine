package filelock

import (
	"errors"
	"os"
	"testing"
)

func TestExclusiveUntilClose(t *testing.T) {
	first, err := os.CreateTemp(t.TempDir(), "writer")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	other, err := os.OpenFile(first.Name(), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := Try(first); err != nil {
		t.Fatal(err)
	}
	if err := Try(other); !errors.Is(err, ErrBusy) {
		t.Fatalf("second writer: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := Try(other); err != nil {
		t.Fatalf("released lock: %v", err)
	}
}

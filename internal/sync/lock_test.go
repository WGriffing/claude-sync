package sync

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTryLockRefusesASecondHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), lockFileName)
	first, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	second, err := os.OpenFile(path, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()

	if ok, err := tryLock(first); !ok || err != nil {
		t.Fatalf("first lock: ok=%v err=%v", ok, err)
	}
	if ok, err := tryLock(second); ok || err != nil {
		t.Fatalf("second lock should be refused: ok=%v err=%v", ok, err)
	}
	_ = first.Close()
	if ok, err := tryLock(second); !ok || err != nil {
		t.Fatalf("lock should be free once the holder closes: ok=%v err=%v", ok, err)
	}
}

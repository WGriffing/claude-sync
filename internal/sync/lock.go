package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// lockFileName lives next to state.json. One claude-sync process holds it at
// a time, from loading sync state until the process exits, so concurrent runs
// (hooks from several sessions, a shell, a cron job) can't overwrite each
// other's state. The OS releases it if the process dies.
const lockFileName = "sync.lock"

// LockTimeout is how long a run waits for another to finish.
var LockTimeout = 2 * time.Minute

// heldLock keeps the lock file open, and so locked, for the process lifetime.
var heldLock *os.File

func acquireProcessLock(stateDir string, quiet bool) error {
	if heldLock != nil {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(stateDir, lockFileName), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return fmt.Errorf("failed to open lock file: %w", err)
	}

	deadline := time.Now().Add(LockTimeout)
	announced := false
	for {
		locked, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("failed to lock %s: %w", f.Name(), err)
		}
		if locked {
			heldLock = f
			return nil
		}
		if time.Now().After(deadline) {
			_ = f.Close()
			return fmt.Errorf("another claude-sync is still running after %s (lock: %s)", LockTimeout, f.Name())
		}
		if !announced && !quiet {
			fmt.Fprintln(os.Stderr, "Waiting for another claude-sync to finish...")
			announced = true
		}
		time.Sleep(200 * time.Millisecond)
	}
}

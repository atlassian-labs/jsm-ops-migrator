package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// A file another program holds is tried again. One that is missing is not:
// no wait makes it appear, and a run removes such a file at every start and
// end.
func TestRetryStopsAtAMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	tries := 0
	err := retryHeld(true, func() error {
		tries++
		return os.Remove(missing)
	})
	if !errors.Is(err, fs.ErrNotExist) || tries != 1 {
		t.Fatalf("a missing file was tried %d times: %v", tries, err)
	}

	held := errors.New("held by another program")
	tries = 0
	err = retryHeld(true, func() error {
		if tries++; tries < 3 {
			return held
		}
		return nil
	})
	if err != nil || tries != 3 {
		t.Fatalf("a held file was tried %d times: %v", tries, err)
	}

	tries = 0
	err = retryHeld(false, func() error {
		tries++
		return held
	})
	if !errors.Is(err, held) || tries != 1 {
		t.Fatalf("without retries the file was tried %d times: %v", tries, err)
	}
}

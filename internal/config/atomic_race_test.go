package config

import (
	"path/filepath"
	"testing"
)

// A reader must never fail because a writer is replacing the file.
func TestReadWhileReplacing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "peers.json")
	if err := WriteJSONAtomic(path, map[string]int{"n": 0}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		for i := range 100 {
			if err := WriteJSONAtomic(path, map[string]int{"n": i}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
			var v map[string]int
			if err := ReadJSON(path, &v); err != nil {
				t.Fatal(err)
			}
		}
	}
}

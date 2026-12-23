package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dhis2/facility-hub/internal/hubcrypto"
)

// slotStore is an unlocked store with a key slot, as an active hub's.
func slotStore(t *testing.T) (*Store, string, hubcrypto.Key) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMeta("mode", "active"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertCredentials("nurse_a", "uid", []byte("salt"), []byte("slot")); err != nil {
		t.Fatal(err)
	}
	return s, path, k
}

// O-36: a reset cut short half-way through removing the data file. With the key slots
// and the mode still there, the hub could be neither unlocked nor set up.
func TestWipeCutShortCanBeSetUp(t *testing.T) {
	s, path, _ := slotStore(t)
	s.SetDK(nil)
	// The first file goes, the second does not: a folder with something in it.
	block := DataPath(path) + "-wal"
	if err := os.MkdirAll(filepath.Join(block, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.Wipe()
	s.Close()
	os.RemoveAll(block)

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if m := s.Meta("mode"); m != "" {
		t.Errorf("mode %q after a reset cut short", m)
	}
	k, _ := hubcrypto.NewKey()
	if err := s.SetDK(k); err != nil {
		t.Errorf("a new set-up cannot open the store: %v", err)
	}
}

// O-36: when the key slots cannot be read, the store does not take it that there are
// none: it would remove the data file as left by an interrupted set-up.
func TestSetDKKeepsDataFileWhenSlotsCannotBeRead(t *testing.T) {
	s, path, k := slotStore(t)
	defer s.Close()
	s.SetDK(nil)
	if _, err := s.Keys.Exec(`ALTER TABLE key_slots RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	wrong, _ := hubcrypto.NewKey()
	if err := s.SetDK(wrong); err == nil {
		t.Fatal("a wrong key opened the store")
	}
	if _, err := os.Stat(DataPath(path)); err != nil {
		t.Fatalf("the data file is gone: %v", err)
	}
	if _, err := s.Keys.Exec(`ALTER TABLE away RENAME TO key_slots`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDK(k); err != nil {
		t.Fatalf("the right key no longer opens the store: %v", err)
	}
}

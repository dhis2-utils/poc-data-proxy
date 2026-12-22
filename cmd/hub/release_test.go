package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dhis2/facility-hub/internal/upgrade"
)

// O-38: a release is signed only with the key its programs trust, and the key can be
// changed as docs/OPERATIONS.md ("Signing releases") says: one release, signed with the
// old key, trusts both; the next, signed with the new key, trusts only that.
func TestReleaseSignedWithTheTrustedKey(t *testing.T) {
	dir := t.TempDir()
	pub := map[string]string{}
	for _, k := range []string{"old", "new"} {
		if err := keygen([]string{"-out", filepath.Join(dir, k)}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(dir, k+".pub"))
		pub[k] = strings.TrimSpace(string(b))
	}
	bin := filepath.Join(dir, "hub")
	os.WriteFile(bin, []byte("program"), 0o755)
	both := pub["old"] + "," + pub["new"]
	for _, tc := range []struct {
		key, trusted string
		ok           bool
		takenBy      []string // what the hubs that take it trust
		refusedBy    []string
	}{
		{"old", pub["old"], true, []string{pub["old"], both}, []string{pub["new"]}},
		{"old", both, true, []string{pub["old"], both}, []string{pub["new"]}},
		{"new", pub["new"], true, []string{both, pub["new"]}, []string{pub["old"]}},
		{"new", pub["old"], false, nil, nil}, // the next release would be refused
		{"new", both, false, nil, nil},       // installed hubs would refuse it
		{"old", pub["new"], false, nil, nil}, // the change without its release in between
	} {
		out := filepath.Join(t.TempDir(), "out")
		err := release([]string{"-key", filepath.Join(dir, tc.key+".key"), "-trusted", tc.trusted, "-dir", out,
			"-version", "0.3.0", "linux/arm64=" + bin})
		if (err == nil) != tc.ok {
			t.Errorf("signed with the %s key, trusting %s: %v", tc.key, tc.trusted, err)
			continue
		}
		sig, serr := os.ReadFile(filepath.Join(out, "release.json.sig"))
		if (serr == nil) != tc.ok {
			t.Errorf("signature written: %v", serr)
		}
		raw, _ := os.ReadFile(filepath.Join(out, "release.json"))
		for _, k := range tc.takenBy {
			if !upgrade.Verify(k, raw, sig) {
				t.Errorf("signed with the %s key: refused by hubs that trust %s", tc.key, k)
			}
		}
		for _, k := range tc.refusedBy {
			if upgrade.Verify(k, raw, sig) {
				t.Errorf("signed with the %s key: taken by hubs that trust %s", tc.key, k)
			}
		}
	}
}

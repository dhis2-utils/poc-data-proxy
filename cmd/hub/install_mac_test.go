package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// macInstall runs macos/install.sh as on a Mac without a real one: the commands that
// change the system do nothing, and curl reads the release from a folder.
type macInstall struct {
	t                                    *testing.T
	home, stubs, rel, script, releaseKey string
}

func newMacInstall(t *testing.T) *macInstall {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a shell script")
	}
	for _, c := range []string{"bash", "python3"} {
		if _, err := exec.LookPath(c); err != nil {
			t.Skipf("%s not installed", c)
		}
	}
	dir := t.TempDir()
	m := &macInstall{t: t, home: filepath.Join(dir, "home"), stubs: filepath.Join(dir, "stubs"),
		rel: filepath.Join(dir, "release"), script: filepath.Join(dir, "install.sh"), releaseKey: filepath.Join(dir, "release-key")}
	for _, d := range []string{m.home, m.stubs, m.rel} {
		os.MkdirAll(d, 0o755)
	}
	if err := keygen([]string{"-out", m.releaseKey}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(m.releaseKey + ".pub")
	src, err := os.ReadFile("../../macos/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^RELEASE_KEY=".*"$`)
	m.write(m.script, line.ReplaceAllString(string(src), `RELEASE_KEY="`+strings.TrimSpace(string(b))+`"`))
	for name, body := range map[string]string{
		"uname":     `if [ "$1" = -m ]; then echo arm64; else echo Darwin; fi`,
		"curl":      `while [ $# -gt 1 ]; do if [ "$1" = -o ]; then out=$2; fi; shift; done; exec cp "$RELEASE/$(basename "$1")" "$out"`,
		"launchctl": "", "security": "", "sudo": "cat >/dev/null", "xattr": "",
	} {
		m.write(filepath.Join(m.stubs, name), "#!/bin/bash\n"+body+"\n")
	}
	return m
}

func (m *macInstall) write(path, body string) {
	m.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

// program stands in for a hub of a version; it compares versions as the real one does.
func program(version string) string {
	s := "#!/bin/bash\nif [ \"$1\" = init ]; then printf 'url=https://dhis2.local\\nca_name=hub\\n' >\"$3/install.ini\"; exit; fi\nif [ $# = 1 ]; then echo " + version + "; exit; fi\ncase \"$2\" in\n"
	for _, other := range []string{"0.2.0", "0.2.0-ci.57", "0.2.1"} {
		s += other + ") echo " + versionAgainst(version, other) + " ;;\n"
	}
	return s + "esac\n"
}

func (m *macInstall) run(args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{m.script}, args...)...)
	cmd.Env = append(os.Environ(), "HOME="+m.home, "RELEASE="+m.rel, "PATH="+m.stubs+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (m *macInstall) installed() string {
	return filepath.Join(m.home, "Library/Application Support/DHIS2 Facility Hub/bin/hub")
}

// version is that of the hub now installed; "" when there is none.
func (m *macInstall) version() string {
	out, _ := exec.Command(m.installed(), "version").Output()
	return strings.TrimSpace(string(out))
}

func (m *macInstall) sign(key, version, hub string) {
	m.t.Helper()
	if err := release([]string{"-key", key + ".key", "-dir", m.rel, "-version", version, "darwin/arm64=" + hub}); err != nil {
		m.t.Fatal(err)
	}
}

// The installer on a Mac never puts an older hub over a newer one. It compared with
// sort -V, for which the CI build 0.2.0-ci.57 is newer than the release 0.2.0 (O-38,
// the critical review's M4).
func TestMacInstallKeepsNewerHub(t *testing.T) {
	for _, tc := range [][3]string{ // installed, offered, what it has after
		{"0.2.0", "0.2.0-ci.57", "0.2.0"},
		{"0.2.0-ci.57", "0.2.0", "0.2.0"},
		{"0.2.1", "0.2.0", "0.2.1"},
		{"0.2.0", "0.2.1", "0.2.1"},
		{"", "0.2.0", "0.2.0"},
	} {
		m := newMacInstall(t)
		if tc[0] != "" {
			os.MkdirAll(filepath.Dir(m.installed()), 0o755)
			m.write(m.installed(), program(tc[0]))
		}
		hub := filepath.Join(m.home, "hub")
		m.write(hub, program(tc[1]))
		out, err := m.run("--hub", hub)
		if got := m.version(); err != nil || got != tc[2] {
			t.Errorf("%s offered to a Mac with %q: it has %q, want %s (%v)\n%s", tc[1], tc[0], got, tc[2], err, out)
		}
	}
}

// A release is installed only if its manifest carries the supplier's signature and the
// program matches it (O-38, the rest of R-49), and only as the version it says it is: an
// old release, properly signed, may have faults known since.
func TestMacInstallChecksSignature(t *testing.T) {
	changed := program("0.2.1") + "# changed\n"
	for _, tc := range []struct {
		name string
		edit func(m *macInstall)
		ok   bool
	}{
		{"as published", func(*macInstall) {}, true},
		{"another program, with its checksum in the manifest", func(m *macInstall) {
			sig, _ := os.ReadFile(filepath.Join(m.rel, "release.json.sig"))
			m.write(filepath.Join(m.home, "bad"), changed)
			m.sign(m.releaseKey, "0.2.1", filepath.Join(m.home, "bad"))
			m.write(filepath.Join(m.rel, "release.json.sig"), string(sig))
		}, false},
		{"signed with another key", func(m *macInstall) {
			keygen([]string{"-out", filepath.Join(m.home, "other")})
			m.sign(filepath.Join(m.home, "other"), "0.2.1", filepath.Join(m.home, "hub"))
		}, false},
		{"another program", func(m *macInstall) { m.write(filepath.Join(m.rel, "hub-darwin-arm64"), changed) }, false},
		{"an older release under this version", func(m *macInstall) {
			m.write(filepath.Join(m.home, "old"), program("0.2.0"))
			m.sign(m.releaseKey, "0.2.0", filepath.Join(m.home, "old"))
		}, false},
		{"no signature", func(m *macInstall) { m.write(filepath.Join(m.rel, "release.json.sig"), "") }, false},
	} {
		m := newMacInstall(t)
		m.write(filepath.Join(m.home, "hub"), program("0.2.1"))
		m.sign(m.releaseKey, "0.2.1", filepath.Join(m.home, "hub"))
		tc.edit(m)
		out, err := m.run("--version", "0.2.1")
		if got := m.version(); (err == nil) != tc.ok || (got != "") != tc.ok {
			t.Errorf("%s: installed %q, %v\n%s", tc.name, got, err, out)
		}
	}
}

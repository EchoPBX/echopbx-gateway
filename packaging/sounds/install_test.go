package sounds_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const include = "#include /var/lib/asterisk/echopbx/musiconhold.conf"

func install(t *testing.T, dest, binary string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command("sh", "-c", `umask 077; exec sh install.sh "$1"`, "sh", binary)
	cmd.Env = append(os.Environ(), "DESTDIR="+dest, "SKIP_SYSTEMD=1")
	return cmd.CombinedOutput()
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantMode(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode {
		t.Errorf("%s is %o, want %o", path, info.Mode().Perm(), mode)
	}
}

func setup(t *testing.T) (dest, binary string) {
	t.Helper()
	dest = t.TempDir()
	binary = filepath.Join(t.TempDir(), "echopbx-sounds")
	if err := os.WriteFile(binary, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dest, binary
}

func TestInstallScript(t *testing.T) {
	dest, binary := setup(t)
	moh := filepath.Join(dest, "etc/asterisk/musiconhold.conf")
	// No newline at the end: the include must still get a line of its own.
	original := "[default]\nmode=files\ndirectory=moh"
	if err := os.MkdirAll(filepath.Dir(moh), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moh, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(dest, "etc/echopbx/sounds.env")
	classes := filepath.Join(dest, "var/lib/asterisk/echopbx/musiconhold.conf")

	if out, err := install(t, dest, binary); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := read(t, classes); got != "" {
		t.Errorf("class file = %q", got)
	}
	wantMode(t, env, 0o640)
	if err := os.WriteFile(env, []byte("ECHOPBX_URL=https://mine\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(classes, []byte("[echopbx-t001-m1]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := install(t, dest, binary); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	if got := read(t, moh); got != original+"\n"+include+"\n" {
		t.Errorf("musiconhold.conf = %q", got)
	}
	if got := read(t, moh+".bak-echopbx"); got != original {
		t.Errorf("backup = %q", got)
	}
	if got := read(t, env); got != "ECHOPBX_URL=https://mine\n" {
		t.Errorf("sounds.env = %q", got)
	}
	if got := read(t, classes); got != "[echopbx-t001-m1]\n" {
		t.Errorf("class file = %q", got)
	}
	for path, mode := range map[string]os.FileMode{
		"usr/local/bin/echopbx-sounds":              0o755,
		"etc/systemd/system/echopbx-sounds.service": 0o644,
		"var/lib/asterisk/echopbx":                  0o755,
		"var/lib/asterisk/echopbx/music":            0o755,
		"var/lib/asterisk/echopbx/musiconhold.conf": 0o644,
		"var/lib/asterisk/sounds/echopbx":           0o755,
		"var/lib/asterisk/sounds":                   0o755,
		"var/lib/asterisk":                          0o755,
		"etc/asterisk/musiconhold.conf.bak-echopbx": 0o644,
		"etc/echopbx":                               0o755,
	} {
		wantMode(t, filepath.Join(dest, path), mode)
	}
	unit := read(t, filepath.Join(dest, "etc/systemd/system/echopbx-sounds.service"))
	for _, line := range []string{
		"User=asterisk", "EnvironmentFile=/etc/echopbx/sounds.env", "Restart=always", "ProtectSystem=strict",
		"ReadWritePaths=/var/lib/asterisk/sounds/echopbx /var/lib/asterisk/echopbx",
		"ExecStart=/usr/local/bin/echopbx-sounds",
	} {
		if !strings.Contains(unit, "\n"+line+"\n") {
			t.Errorf("unit lacks %q", line)
		}
	}
}

// Without Asterisk's file nothing is installed.
func TestInstallScriptNeedsMusiconholdConf(t *testing.T) {
	dest, binary := setup(t)
	if out, err := install(t, dest, binary); err == nil {
		t.Fatalf("installed:\n%s", out)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("wrote %v", entries)
	}
}

// A write that fails half way, as on a full disk, leaves Asterisk's file and
// its backup either whole or untouched.
func TestInstallScriptWritesMusiconholdConfWhole(t *testing.T) {
	original := "[default]\nmode=files\ndirectory=moh\n"
	for name, fake := range map[string]string{
		// Leaves a partial copy behind and fails.
		"cp": `for dest; do :; done
case "$dest" in *musiconhold.conf*) printf half >"$dest"; exit 1 ;; esac
exec /bin/cp "$@"`,
		// Fails to put the new file in place.
		"mv": `for dest; do :; done
case "$dest" in */musiconhold.conf) exit 1 ;; esac
exec /bin/mv "$@"`,
	} {
		t.Run(name, func(t *testing.T) {
			dest, binary := setup(t)
			moh := writeMOH(t, filepath.Join(dest, "etc/asterisk/musiconhold.conf"), original)
			shims := t.TempDir()
			if err := os.WriteFile(filepath.Join(shims, name), []byte("#!/bin/sh\n"+fake+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := os.Getenv("PATH")
			t.Setenv("PATH", shims+":"+path)
			if out, err := install(t, dest, binary); err == nil {
				t.Fatalf("no failure:\n%s", out)
			}
			if got := read(t, moh); got != original {
				t.Errorf("musiconhold.conf = %q", got)
			}
			t.Setenv("PATH", path)
			if out, err := install(t, dest, binary); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := read(t, moh+".bak-echopbx"); got != original {
				t.Errorf("backup = %q", got)
			}
			if got := read(t, moh); got != original+include+"\n" {
				t.Errorf("musiconhold.conf = %q", got)
			}
			if entries, _ := os.ReadDir(filepath.Dir(moh)); len(entries) != 2 {
				t.Errorf("left behind: %v", entries)
			}
		})
	}
}

func TestInstallScriptKeepsModeAndSymlink(t *testing.T) {
	dest, binary := setup(t)
	target := writeMOH(t, filepath.Join(dest, "etc/asterisk/real.conf"), "[default]\n")
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	moh := filepath.Join(dest, "etc/asterisk/musiconhold.conf")
	if err := os.Symlink(target, moh); err != nil {
		t.Fatal(err)
	}
	if out, err := install(t, dest, binary); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if info, err := os.Lstat(moh); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink is gone: %v", err)
	}
	if got := read(t, target); got != "[default]\n"+include+"\n" {
		t.Errorf("target = %q", got)
	}
	wantMode(t, target, 0o640)
	wantMode(t, moh+".bak-echopbx", 0o640)
}

func writeMOH(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

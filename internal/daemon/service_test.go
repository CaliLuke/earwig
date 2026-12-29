package daemon

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlistHasWorkingDirectoryAndEscapesPaths(t *testing.T) {
	plist := plist("/Applications/Earwig & Tools/earwig", nil)
	if err := xml.Unmarshal([]byte(plist), new(any)); err != nil {
		t.Fatalf("invalid plist XML: %v", err)
	}
	for _, want := range []string{
		"<string>/Applications/Earwig &amp; Tools/earwig</string>",
		"<key>WorkingDirectory</key><string>/Applications/Earwig &amp; Tools</string>",
		"<key>PATH</key>",
	} {
		if !strings.Contains(plist, want) {
			t.Fatalf("plist omitted %q: %s", want, plist)
		}
	}
}

func TestSystemdUnitHasRestartPolicyAndEscapesSpecifiers(t *testing.T) {
	unit := systemdUnit("/opt/Earwig 100%/earwig", nil)
	for _, want := range []string{
		`ExecStart="/opt/Earwig 100%%/earwig" watch`,
		`WorkingDirectory=/opt/Earwig 100%%`,
		"Restart=on-failure",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Fatalf("systemd unit omitted %q: %s", want, unit)
		}
	}
	t.Setenv("XDG_CONFIG_HOME", "/tmp/earwig-config")
	if got := SystemdPath(); got != filepath.Join("/tmp/earwig-config", "systemd", "user", "earwig.service") {
		t.Fatalf("systemd path = %q", got)
	}
}

func stubServiceManager(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("PATH", home)
	for _, command := range []string{"systemctl", "launchctl"} {
		if err := os.WriteFile(filepath.Join(home, command), []byte("#!/bin/sh\n[ \"$2\" = daemon-reload ] && exit 0\n[ \"$ALLOW_SERVICE\" = yes ] && exit 0\necho 'manager error' >&2\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ALLOW_SERVICE", "no")
	path, err := servicePath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstallRollsBackOnManagerFailure(t *testing.T) {
	path := stubServiceManager(t)
	fail := func() {
		t.Helper()
		if err := Install("/opt/new/earwig"); err == nil || !strings.Contains(err.Error(), "manager error") {
			t.Fatalf("lost service manager diagnostic: %v", err)
		}
	}
	fail()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("failed install left service behind: %v", err)
	}
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	fail()
	if old, err := os.ReadFile(path); err != nil || string(old) != "previous" {
		t.Fatalf("failed upgrade lost previous service: %q, %v", old, err)
	}
	t.Setenv("ALLOW_SERVICE", "yes")
	if err := Install("/opt/new/earwig"); err != nil {
		t.Fatal(err)
	}
	if current, err := os.ReadFile(path); err != nil || !strings.Contains(string(current), "/opt/new/earwig") {
		t.Fatalf("upgrade did not publish new service: %q, %v", current, err)
	}
	if files, err := os.ReadDir(filepath.Dir(path)); err != nil || len(files) != 1 {
		t.Fatalf("unexpected leftover files: %v, %v", files, err)
	}
}

func TestUninstallPreservesServiceOnManagerFailure(t *testing.T) {
	path := stubServiceManager(t)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("service"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(); err == nil || !strings.Contains(err.Error(), "manager error") {
		t.Fatalf("lost service manager diagnostic: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("removed active service definition: %v", err)
	}
}

func TestServiceConfigurationOverrides(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("EARWIG_CONFIG", "private & 100%.toml")
	t.Setenv("OMP_PROFILE", "work")
	t.Setenv("CLAUDE_CONFIG_DIR", "/tmp/claude")
	t.Setenv("CODEX_HOME", "/tmp/codex")
	t.Setenv("OPIK_API_KEY", "must-not-leak")
	env, err := serviceEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	mac, linux := plist("/bin/earwig", env), systemdUnit("/bin/earwig", env)
	if !strings.Contains(mac, "<key>EARWIG_CONFIG</key><string>"+xmlText(cwd)+"/private &amp; 100%.toml</string>") ||
		!strings.Contains(linux, `Environment="EARWIG_CONFIG=`+strings.ReplaceAll(cwd, "%", "%%")+`/private & 100%%.toml"`) {
		t.Fatalf("config path was not resolved and escaped: %s, %s", mac, linux)
	}
	for _, s := range []string{mac, linux} {
		if strings.Contains(s, "must-not-leak") || !strings.Contains(s, "OMP_PROFILE") || !strings.Contains(s, "/tmp/codex") || !strings.Contains(s, "/tmp/claude") {
			t.Fatalf("incorrect service environment: %s", s)
		}
	}
}

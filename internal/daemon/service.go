package daemon

import (
	"bytes"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/CaliLuke/earwig/internal/atomicfile"
)

// Only persist configuration selectors, never credentials from the install shell.
func serviceEnvironment() ([]string, error) {
	var env []string
	for _, name := range []string{"EARWIG_CONFIG", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CONFIG_DIR", "PI_CODING_AGENT_DIR", "PI_PROFILE", "OMP_PROFILE", "OPIK_PROJECT_NAME"} {
		value, ok := os.LookupEnv(name)
		if !ok {
			continue
		}
		// OMP resolves its relative paths from HOME. The other paths are
		// relative to the installer, which may differ from the daemon's cwd.
		if value != "" && (name == "EARWIG_CONFIG" || name == "CLAUDE_CONFIG_DIR" || name == "CODEX_HOME") {
			full, err := filepath.Abs(value)
			if err != nil {
				return nil, fmt.Errorf("resolve %s: %w", name, err)
			}
			value = full
		}
		env = append(env, name+"="+value)
	}
	return env, nil
}

func plist(binary string, env []string) string {
	binary = filepath.Clean(binary)
	workingDirectory := filepath.Dir(binary)
	path := os.Getenv("PATH")
	if path == "" {
		path = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
	}
	var settings strings.Builder
	for _, pair := range append(env, "PATH="+path) {
		name, value, _ := strings.Cut(pair, "=")
		fmt.Fprintf(&settings, "<key>%s</key><string>%s</string>", name, xmlText(value))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>Label</key><string>com.caliluke.earwig</string><key>ProgramArguments</key><array><string>%s</string><string>watch</string></array><key>WorkingDirectory</key><string>%s</string><key>EnvironmentVariables</key><dict>%s</dict><key>RunAtLoad</key><true/><key>KeepAlive</key><true/></dict></plist>
`, xmlText(binary), xmlText(workingDirectory), settings.String())
}

func xmlText(value string) string {
	var out bytes.Buffer
	_ = xml.EscapeText(&out, []byte(value))
	return out.String()
}

func PlistPath() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, "Library", "LaunchAgents", "com.caliluke.earwig.plist")
}

func systemdUnit(binary string, env []string) string {
	binary = filepath.Clean(binary)
	workingDirectory := filepath.Dir(binary)
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	quote := func(value string) string { return strconv.Quote(strings.ReplaceAll(value, "%", "%%")) }
	var settings strings.Builder
	for _, pair := range append(env, "PATH="+path) {
		fmt.Fprintf(&settings, "Environment=%s\n", quote(pair))
	}
	// WorkingDirectory takes a literal path, unlike the argument list in ExecStart.
	return fmt.Sprintf(`[Unit]
Description=Earwig agent transcript capture daemon
After=network-online.target

[Service]
Type=simple
ExecStart=%s watch
WorkingDirectory=%s
%sRestart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
`, quote(binary), strings.ReplaceAll(workingDirectory, "%", "%%"), settings.String())
}

func SystemdPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "systemd", "user", "earwig.service")
}

func ServiceDefinition(binary string) (string, error) {
	if !filepath.IsAbs(binary) {
		return "", errors.New("service executable must be an absolute path")
	}
	if strings.ContainsAny(binary, "\n\r") {
		return "", errors.New("service executable must not contain a line break")
	}
	env, err := serviceEnvironment()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return plist(binary, env), nil
	case "linux":
		return systemdUnit(binary, env), nil
	default:
		return "", fmt.Errorf("service installation is unsupported on %s", runtime.GOOS)
	}
}

func servicePath() (string, error) {
	var path string
	switch runtime.GOOS {
	case "darwin":
		path = PlistPath()
	case "linux":
		path = SystemdPath()
	default:
		return "", fmt.Errorf("service installation is unsupported on %s", runtime.GOOS)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("expected absolute service path, got %q", path)
	}
	return path, nil
}

func serviceCommand(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func Install(binary string) error {
	definition, err := ServiceDefinition(binary)
	if err != nil {
		return err
	}
	path, err := servicePath()
	if err != nil {
		return err
	}
	// Keep the original inode (including its permissions) until the manager
	// accepts the replacement. A failed install must not start at next login.
	backup := path + ".backup-" + rand.Text()
	err = os.Link(path, backup)
	existing := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = atomicfile.Write(path, []byte(definition)); err != nil {
		if existing {
			return errors.Join(err, os.Remove(backup))
		}
		return err
	}
	if err = activateService(path); err != nil {
		var rollbackErr error
		if existing {
			rollbackErr = os.Rename(backup, path)
		} else {
			rollbackErr = os.Remove(path)
		}
		if runtime.GOOS == "linux" && rollbackErr == nil {
			rollbackErr = serviceCommand("systemctl", "--user", "daemon-reload")
		}
		return errors.Join(err, rollbackErr)
	}
	if existing {
		return os.Remove(backup)
	}
	return nil
}

func activateService(path string) error {
	if runtime.GOOS == "darwin" {
		return serviceCommand("launchctl", "bootstrap", "gui/"+strconv.Itoa(os.Getuid()), path)
	}
	if err := serviceCommand("systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	return serviceCommand("systemctl", "--user", "enable", "--now", "earwig.service")
}

func Uninstall() error {
	path, err := servicePath()
	if err != nil {
		return err
	}
	if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		err = serviceCommand("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/com.caliluke.earwig")
	} else {
		err = serviceCommand("systemctl", "--user", "disable", "--now", "earwig.service")
	}
	if err != nil {
		return err
	}
	if err = os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if runtime.GOOS == "linux" {
		return serviceCommand("systemctl", "--user", "daemon-reload")
	}
	return nil
}

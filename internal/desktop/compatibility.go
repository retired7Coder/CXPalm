package desktop

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// The desktop package and CLI have independent version numbers. A new desktop
// must also use a verified app-server protocol before this adapter can write.
type CodexCompatibility struct {
	DesktopVersion string `json:"desktopVersion,omitempty"`
	CLIVersion     string `json:"cliVersion,omitempty"`
	Transport      string `json:"transport"`
}

var codexVersionPattern = regexp.MustCompile(`\d+\.\d+\.\d+(?:\.\d+)?`)

func versionParts(value string) ([4]int, error) {
	var parts [4]int
	version := codexVersionPattern.FindString(value)
	if version == "" {
		return parts, fmt.Errorf("unrecognized Codex version %q", value)
	}
	for i, text := range strings.Split(version, ".") {
		parts[i], _ = strconv.Atoi(text)
	}
	return parts, nil
}

func codexCompatibility(desktopVersion, cliVersion string) (CodexCompatibility, error) {
	result := CodexCompatibility{DesktopVersion: desktopVersion, CLIVersion: cliVersion, Transport: "legacy-ipc"}
	if desktopVersion != "" {
		version, err := versionParts(desktopVersion)
		if err != nil {
			return result, err
		}
		if version[0] < 26 || version[0] == 26 && version[1] < 1117 {
			return result, nil
		}
	}
	result.Transport = "app-server-proxy"
	version, err := versionParts(cliVersion)
	if err != nil || version[0] != 0 || version[1] != 171 {
		return result, fmt.Errorf("Codex %s / CLI %s needs a newer CXPalm adapter (verified CLI protocol: 0.171.x)", desktopVersion, cliVersion)
	}
	return result, nil
}

func proxyIPCPath() string { return platformProxyIPCPath() }

func defaultUnixIPCPath() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, _ := os.UserHomeDir()
		home = filepath.Join(userHome, ".codex")
	}
	return filepath.Join(home, "ipc", "ipc.sock")
}

func resolveProxyCLI() (string, string, error) {
	if path, version, err := platformProxyCLI(); path != "" || err != nil {
		return path, version, err
	}
	path, err := officialCLI("")
	if err != nil {
		return "", "", err
	}
	self, _ := os.Executable()
	if strings.EqualFold(filepath.Clean(path), filepath.Clean(self)) {
		return "", "", fmt.Errorf("Codex bridge cannot execute itself")
	}
	return path, "", nil
}

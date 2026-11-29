//go:build !windows

package desktop

import (
	"net"
	"os"
	"path/filepath"
)

func platformProxyCLI() (string, string, error) { return "", "", nil }
func platformProxyIPCPath() string {
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		userHome, _ := os.UserHomeDir()
		home = filepath.Join(userHome, ".codex")
	}
	return filepath.Join(home, "ipc", "cxpalm-proxy.sock")
}
func listenProxyIPC(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", path)
	if err == nil {
		err = os.Chmod(path, 0600)
		if err != nil {
			listener.Close()
			return nil, err
		}
	}
	return listener, err
}

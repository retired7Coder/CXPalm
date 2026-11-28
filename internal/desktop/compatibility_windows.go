//go:build windows

package desktop

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func platformProxyIPCPath() string {
	current, err := user.Current()
	identity := os.Getenv("USERPROFILE")
	if err == nil {
		identity = current.Uid
	}
	sum := sha256.Sum256([]byte(strings.ToLower(identity)))
	return `\\.\pipe\cxpalm-codex-` + hex.EncodeToString(sum[:8])
}

func listenProxyIPC(path string) (net.Listener, error) {
	current, err := user.Current()
	if err != nil {
		return nil, err
	}
	return winio.ListenPipe(path, &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;" + current.Uid + ")",
		InputBufferSize:    65536, OutputBufferSize: 65536,
	})
}

func platformProxyCLI() (string, string, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return "", "", err
	}
	defer windows.CloseHandle(snapshot)
	parents := map[uint32]uint32{}
	entry := windows.ProcessEntry32{}
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		parents[entry.ProcessID] = entry.ParentProcessID
	}
	for pid, depth := uint32(os.Getppid()), 0; pid != 0 && depth < 12; pid, depth = parents[pid], depth+1 {
		process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			continue
		}
		buffer := make([]uint16, 32768)
		length := uint32(len(buffer))
		err = windows.QueryFullProcessImageName(process, 0, &buffer[0], &length)
		windows.CloseHandle(process)
		if err != nil {
			continue
		}
		path := windows.UTF16ToString(buffer[:length])
		if !strings.EqualFold(filepath.Base(path), "ChatGPT.exe") {
			continue
		}
		packageName := filepath.Base(filepath.Dir(filepath.Dir(path)))
		if !strings.HasPrefix(packageName, "OpenAI.Codex_") {
			continue
		}
		version := strings.Split(strings.TrimPrefix(packageName, "OpenAI.Codex_"), "_")[0]
		resources := filepath.Join(filepath.Dir(path), "resources")
		target := filepath.Join(os.Getenv("LOCALAPPDATA"), "CXPalm", "codex-runtimes", version)
		if err := os.MkdirAll(target, 0700); err != nil {
			return "", version, err
		}
		// MSIX resource executables cannot be launched directly outside the
		// package. Relocate their signed bytes, as the desktop itself does.
		for _, name := range []string{"codex.exe", "codex-code-mode-host.exe", "codex-command-runner.exe", "codex-windows-sandbox-setup.exe"} {
			source := filepath.Join(resources, name)
			destination := filepath.Join(target, name)
			info, err := os.Stat(source)
			if err != nil {
				return "", version, err
			}
			if existing, err := os.Stat(destination); err == nil && existing.Size() == info.Size() && existing.ModTime().Equal(info.ModTime()) {
				continue
			}
			if err := copyProxyRuntime(source, destination); err != nil {
				return "", version, err
			}
			os.Chtimes(destination, info.ModTime(), info.ModTime())
		}
		return filepath.Join(target, "codex.exe"), version, nil
	}
	return "", "", nil
}

func copyProxyRuntime(source, destination string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.CreateTemp(filepath.Dir(destination), ".codex-runtime-*")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	_, err = io.Copy(output, input)
	closeErr := output.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(output.Name(), destination); err != nil {
		return fmt.Errorf("install Codex runtime: %w", err)
	}
	return nil
}

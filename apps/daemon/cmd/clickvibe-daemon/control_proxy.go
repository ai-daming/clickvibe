package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

func listenLoginProxy(proxy config.LoginProxy) (*net.UnixListener, string, error) {
	var header string
	switch proxy.Provider {
	case config.LoginProxyCaddy:
		header = "X-Forwarded-For"
	case config.LoginProxyCloudflare:
		header = "CF-Connecting-IP"
	default:
		return nil, "", fmt.Errorf("invalid login proxy provider")
	}

	group, err := loginProxyDirectoryGroup(filepath.Dir(proxy.Socket))
	if err != nil {
		return nil, "", err
	}
	listener, err := sysproc.ListenUnix(proxy.Socket)
	if err != nil {
		return nil, "", err
	}
	if err := setLoginProxySocketMode(proxy.Socket, group); err != nil {
		_ = listener.Close()
		return nil, "", err
	}
	return listener, header, nil
}

// Walk from the root so every component is protected against replacement
// before inspecting the next. A sticky ancestor such as /tmp also protects
// its root- or daemon-owned children.
func loginProxyDirectoryGroup(dir string) (uint32, error) {
	uid := uint32(os.Getuid())
	path := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(dir, path), path) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return 0, fmt.Errorf("inspect login proxy directory: %w", err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		mode := info.Mode()
		if path == dir {
			if !mode.IsDir() || stat.Uid != uid || mode.Perm() != 0750 || mode&os.ModeSetgid == 0 {
				return 0, fmt.Errorf("login proxy socket directory %q must be daemon-owned with mode 2750 and the dedicated proxy group", dir)
			}
			return stat.Gid, nil
		}
		if !mode.IsDir() || (stat.Uid != 0 && stat.Uid != uid) ||
			(mode.Perm()&0022 != 0 && mode&os.ModeSticky == 0) {
			return 0, fmt.Errorf("unsafe login proxy directory component %q (requires a real directory owned by root or the daemon and protected from replacement)", path)
		}
	}
	return 0, fmt.Errorf("login proxy socket directory must be an absolute path")
}

func setLoginProxySocketMode(path string, group uint32) error {
	if err := os.Chmod(path, 0660); err != nil {
		return fmt.Errorf("set login proxy socket mode: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("verify login proxy socket: %w", err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0660 ||
		stat.Uid != uint32(os.Getuid()) || stat.Gid != group {
		return fmt.Errorf("login proxy socket must be daemon-owned with mode 0660 and inherit the proxy directory group")
	}
	return nil
}

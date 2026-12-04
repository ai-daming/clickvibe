//go:build linux

package sysproc

// socketPathLimit is the maximum accepted socket path length in
// bytes, excluding the NUL terminator. Linux's sockaddr_un sun_path
// holds 108 bytes including the terminator, leaving 107 usable path
// bytes.
const socketPathLimit = 107

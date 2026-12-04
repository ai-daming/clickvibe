//go:build darwin

package sysproc

// socketPathLimit is the maximum accepted socket path length in
// bytes, excluding the NUL terminator. Darwin's sockaddr_un sun_path
// holds 104 bytes including the terminator, leaving 103 usable path
// bytes.
const socketPathLimit = 103

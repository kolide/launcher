//go:build darwin || linux

package runner

import (
	"context"
	"net"
)

// testUserServerListener listens on socketPath the same way the desktop user server does
func testUserServerListener(ctx context.Context, socketPath string) (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(ctx, "unix", socketPath)
}

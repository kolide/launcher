//go:build windows

package runner

import (
	"context"
	"net"

	"github.com/Microsoft/go-winio"
)

// testUserServerListener listens on socketPath the same way the desktop user server does.
// winio.ListenPipe does not accept a context, so ctx is unused here.
func testUserServerListener(_ context.Context, socketPath string) (net.Listener, error) {
	return winio.ListenPipe(socketPath, nil)
}

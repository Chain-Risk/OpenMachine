package lifecycle

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
)

// ForwardTCPToVsock binds a local TCP port on the host and tunnels every accepted connection
// through Firecracker's vsock UDS multiplexer to the specified guest vsock port.
func (m *Manager) ForwardTCPToVsock(ctx context.Context, workspaceID string, listenAddr string, guestVsockPort uint32) (net.Listener, error) {
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", listenAddr, err)
	}

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go m.proxyConn(workspaceID, guestVsockPort, client)
		}
	}()

	return ln, nil
}

func (m *Manager) proxyConn(workspaceID string, guestVsockPort uint32, client net.Conn) {
	defer client.Close()

	upstream, err := m.DialGuestVsock(workspaceID, guestVsockPort)
	if err != nil {
		log.Printf("[bridge] vsock dial failed for %s:%d: %v", workspaceID, guestVsockPort, err)
		return
	}
	defer upstream.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, client)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		done <- struct{}{}
	}()
	<-done
}

// GetRuntime returns a copy of the workspace runtime metadata.
func (m *Manager) GetRuntime(workspaceID string) (*WorkspaceRuntime, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt, ok := m.vms[workspaceID]
	if !ok {
		return nil, false
	}
	return cloneRuntime(rt), true
}

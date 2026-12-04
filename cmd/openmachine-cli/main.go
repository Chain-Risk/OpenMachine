package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

func newUnixClient(sock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
		},
	}
}

func allocateFreeLocalAddr() (string, int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", 0, err
	}
	defer ln.Close()
	addr := ln.Addr().(*net.TCPAddr)
	return fmt.Sprintf("127.0.0.1:%d", addr.Port), addr.Port, nil
}

func waitForTCPReady(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for SSH tunnel on %s", addr)
}

func runSSH(client *http.Client, id string, extraArgs []string) error {
	resp, err := client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/start", id), "application/json", nil)
	if err != nil {
		return fmt.Errorf("start workspace: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("start workspace failed (%d): %s", resp.StatusCode, string(body))
	}

	localAddr, port, err := allocateFreeLocalAddr()
	if err != nil {
		return fmt.Errorf("allocate local port: %w", err)
	}

	payload := fmt.Sprintf(`{"local_addr":%q,"service":"ssh"}`, localAddr)
	fResp, err := client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/forward", id), "application/json", bytes.NewBufferString(payload))
	if err != nil {
		return fmt.Errorf("forward vsock: %w", err)
	}
	fBody, _ := io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	if fResp.StatusCode >= 400 {
		return fmt.Errorf("forward vsock failed (%d): %s", fResp.StatusCode, string(fBody))
	}

	if err := waitForTCPReady(localAddr, 10*time.Second); err != nil {
		return err
	}

	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		return fmt.Errorf("ssh binary not found in PATH: %w", err)
	}

	sshArgs := []string{
		"ssh",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",

		"-p", strconv.Itoa(port),
		"dev@127.0.0.1",
	}
	sshArgs = append(sshArgs, extraArgs...)

	return syscall.Exec(sshBin, sshArgs, os.Environ())
}

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "usage: openmachine <start|hibernate|status|forward|ssh> <workspace-id> [args...]\n")
		os.Exit(1)
	}
	action, id := os.Args[1], os.Args[2]
	sock := filepath.Join(os.TempDir(), "openmachine-hostd.sock")
	client := newUnixClient(sock)

	if action == "ssh" {
		if err := runSSH(client, id, os.Args[3:]); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	var (
		resp *http.Response
		err  error
	)
	switch action {
	case "status":
		resp, err = client.Get(fmt.Sprintf("http://localhost/v1/workspaces/%s", id))
	case "forward":
		localAddr := "127.0.0.1:2222"
		if len(os.Args) >= 4 {
			localAddr = os.Args[3]
		}
		payload := fmt.Sprintf(`{"local_addr":%q,"service":"ssh"}`, localAddr)
		resp, err = client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/forward", id), "application/json", bytes.NewBufferString(payload))
	default:
		resp, err = client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/%s", id, action), "application/json", nil)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Println(string(body))
	if resp.StatusCode >= 400 {
		os.Exit(1)
	}
}

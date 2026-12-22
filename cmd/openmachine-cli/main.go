package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
)

func hostdSocketPath() string {
	if s := strings.TrimSpace(os.Getenv("OPENMACHINE_HOSTD_SOCK")); s != "" {
		return s
	}
	return filepath.Join(os.TempDir(), "openmachine-hostd.sock")
}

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

func loadConfigBody(explicitPath string, autoDiscover bool) ([]byte, string, error) {
	path := explicitPath
	if path == "" && autoDiscover {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, "", nil
		}
		found, ok := config.FindConfigFile(cwd)
		if !ok {
			return nil, "", nil
		}
		path = found
	}
	if path == "" {
		return nil, "", nil
	}

	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".json" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, "", err
		}
		cfg := config.DefaultWorkspaceConfig()
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, "", fmt.Errorf("parse %s: %w", path, err)
		}
		if err := cfg.Validate(); err != nil {
			return nil, "", fmt.Errorf("validate %s: %w", path, err)
		}
		encoded, err := json.Marshal(cfg)
		return encoded, "application/json", err
	}

	cfg, err := config.LoadFile(path)
	if err != nil {
		return nil, "", err
	}
	encoded, err := json.Marshal(cfg)
	return encoded, "application/json", err
}

func parseConfigFlag(args []string, flagName string) (configPath string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if arg == flagName {
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("missing value for %s", flagName)
			}
			configPath = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(arg, flagName+"=") {
			configPath = strings.TrimPrefix(arg, flagName+"=")
			continue
		}
		rest = append(rest, arg)
	}
	return configPath, rest, nil
}

func postStartWorkspace(client *http.Client, id string, configPath string) (*http.Response, error) {
	body, contentType, err := loadConfigBody(configPath, true)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/start", id), "application/json", nil)
	}
	return client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/start", id), contentType, bytes.NewReader(body))
}

func runSSH(client *http.Client, id string, extraArgs []string) error {
	resp, err := postStartWorkspace(client, id, "")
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
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-p", strconv.Itoa(port),
	}
	if idFile := os.Getenv("OPENMACHINE_SSH_IDENTITY"); idFile != "" {
		sshArgs = append(sshArgs, "-i", idFile)
	}
	sshArgs = append(sshArgs, "dev@127.0.0.1")
	sshArgs = append(sshArgs, extraArgs...)

	return syscall.Exec(sshBin, sshArgs, os.Environ())
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage: openmachine <list|start|hibernate|keep-alive|status|config|delete|forward|ssh> [workspace-id] [args...]\n")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	action := os.Args[1]
	client := newUnixClient(hostdSocketPath())

	if action == "list" {
		resp, err := client.Get("http://localhost/v1/workspaces")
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
		return
	}

	if len(os.Args) < 3 {
		usage()
		os.Exit(1)
	}
	id := os.Args[2]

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
	case "start":
		cfgPath, _, parseErr := parseConfigFlag(os.Args[3:], "--config")
		if parseErr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", parseErr)
			os.Exit(1)
		}
		resp, err = postStartWorkspace(client, id, cfgPath)
	case "status":
		resp, err = client.Get(fmt.Sprintf("http://localhost/v1/workspaces/%s", id))
	case "keep-alive":
		resp, err = client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/keep-alive", id), "application/json", nil)
	case "config":
		filePath, _, parseErr := parseConfigFlag(os.Args[3:], "--file")
		if parseErr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", parseErr)
			os.Exit(1)
		}
		if filePath == "" {
			resp, err = client.Get(fmt.Sprintf("http://localhost/v1/workspaces/%s/config", id))
		} else {
			body, contentType, loadErr := loadConfigBody(filePath, false)
			if loadErr != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", loadErr)
				os.Exit(1)
			}
			req, reqErr := http.NewRequest(http.MethodPut, fmt.Sprintf("http://localhost/v1/workspaces/%s/config", id), bytes.NewReader(body))
			if reqErr != nil {
				err = reqErr
			} else {
				req.Header.Set("Content-Type", contentType)
				resp, err = client.Do(req)
			}
		}
	case "delete":
		req, reqErr := http.NewRequest(http.MethodDelete, fmt.Sprintf("http://localhost/v1/workspaces/%s", id), nil)
		if reqErr != nil {
			err = reqErr
		} else {
			resp, err = client.Do(req)
		}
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

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openmachine-dev/openmachine/internal/config"
	"github.com/openmachine-dev/openmachine/internal/wsutil"
)

const (
	sshConfigBegin = "# BEGIN OpenMachine"
	sshConfigEnd   = "# END OpenMachine"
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
	return fmt.Errorf("timed out waiting for tunnel on %s", addr)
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
		cfg.ApplyDefaults()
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

func parseFlagValue(args []string, flagName string) (val string, rest []string, err error) {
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
			val = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(arg, flagName+"=") {
			val = strings.TrimPrefix(arg, flagName+"=")
			continue
		}
		rest = append(rest, arg)
	}
	return val, rest, nil
}

func hasBoolFlag(args []string, flagName string) (bool, []string) {
	found := false
	rest := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == flagName {
			found = true
			continue
		}
		rest = append(rest, arg)
	}
	return found, rest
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

type bufConn struct {
	net.Conn
	r *bufio.Reader
}

func (b *bufConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

func runProxyLocal(sock string, client *http.Client, id, service string, stdin io.Reader, stdout io.Writer) error {
	resp, err := postStartWorkspace(client, id, "")
	if err != nil {
		return fmt.Errorf("start workspace: %w", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("start workspace failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	conn, err := net.DialTimeout("unix", sock, 5*time.Second)
	if err != nil {
		return fmt.Errorf("dial hostd: %w", err)
	}
	req := fmt.Sprintf("GET /v1/workspaces/%s/tunnel?service=%s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n", id, url.QueryEscape(service))
	if _, err := conn.Write([]byte(req)); err != nil {
		_ = conn.Close()
		return err
	}
	br := bufio.NewReader(conn)
	httpResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return err
	}
	if httpResp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(httpResp.Body, 4096))
		_ = httpResp.Body.Close()
		_ = conn.Close()
		return fmt.Errorf("tunnel failed (%d): %s", httpResp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	bc := &bufConn{Conn: conn, r: br}
	defer bc.Close()

	go func() {
		_, _ = io.Copy(bc, stdin)
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	_, err = io.Copy(stdout, bc)
	return err
}

type stdioStream struct {
	r io.Reader
	w io.Writer
}

func (s stdioStream) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s stdioStream) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s stdioStream) Close() error                { return nil }

func runProxyEdge(edgeURL, id, service, token string, stdin io.Reader, stdout io.Writer) error {
	u, err := url.Parse(strings.TrimRight(edgeURL, "/"))
	if err != nil {
		return fmt.Errorf("invalid edge URL: %w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	case "ws", "wss":
	default:
		return fmt.Errorf("unsupported edge URL scheme %q", u.Scheme)
	}
	u.Path = fmt.Sprintf("/v1/workspaces/%s/ws", id)
	q := u.Query()
	q.Set("service", service)
	u.RawQuery = q.Encode()

	headers := http.Header{}
	if token != "" {
		headers.Set("Authorization", "Bearer "+token)
	}
	ws, err := wsutil.Dial(u.String(), headers)
	if err != nil {
		return err
	}
	return wsutil.Bridge(ws, stdioStream{r: stdin, w: stdout})
}

func normalizeWorkspaceHost(hostOrID, domain string) string {
	trimmed := strings.TrimSuffix(strings.TrimSpace(hostOrID), ".")
	suffix := "." + strings.TrimPrefix(strings.TrimSuffix(domain, "."), ".")
	if domain != "" && strings.HasSuffix(strings.ToLower(trimmed), strings.ToLower(suffix)) {
		return trimmed[:len(trimmed)-len(suffix)]
	}
	return trimmed
}

func buildSSHConfigBlock(domain, edgeURL, binaryPath string) string {
	if domain == "" {
		domain = "openmachine.dev"
	}
	if binaryPath == "" {
		binaryPath = "openmachine"
	}
	proxyCmd := fmt.Sprintf("%s proxy %%h", binaryPath)
	if edgeURL != "" {
		proxyCmd += fmt.Sprintf(" --edge-url %s", edgeURL)
	}
	return fmt.Sprintf(`%s
Host *.%s
    User dev
    ProxyCommand %s
    ForwardAgent yes
    StrictHostKeyChecking accept-new
%s
`, sshConfigBegin, domain, proxyCmd, sshConfigEnd)
}

func updateSSHConfigContent(existing, block string) string {
	start := strings.Index(existing, sshConfigBegin)
	end := strings.Index(existing, sshConfigEnd)
	if start >= 0 && end >= start {
		end += len(sshConfigEnd)
		for end < len(existing) && existing[end] == '\n' {
			end++
		}
		return existing[:start] + block + existing[end:]
	}
	if strings.TrimSpace(existing) == "" {
		return block
	}
	if !strings.HasSuffix(existing, "\n\n") {
		if strings.HasSuffix(existing, "\n") {
			existing += "\n"
		} else {
			existing += "\n\n"
		}
	}
	return existing + block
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

	strictMode := strings.TrimSpace(os.Getenv("OPENMACHINE_SSH_STRICT_HOST_KEY"))
	if strictMode == "" {
		strictMode = "accept-new"
	}

	sshArgs := []string{
		"ssh",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=" + strictMode,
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
	fmt.Fprintf(os.Stderr, "usage: openmachine <list|start|hibernate|keep-alive|status|config|upgrade|delete|forward|desktop|proxy|ssh|ssh-config> [workspace-id] [args...]\n")
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	action := os.Args[1]
	sock := hostdSocketPath()
	client := newUnixClient(sock)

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

	if action == "ssh-config" {
		domain, rest, err := parseFlagValue(os.Args[2:], "--domain")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		edgeURL, rest, err := parseFlagValue(rest, "--edge-url")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		writeFile, _ := hasBoolFlag(rest, "--write")
		block := buildSSHConfigBlock(domain, edgeURL, "openmachine")
		if !writeFile {
			fmt.Print(block)
			return
		}
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		sshDir := filepath.Join(home, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		cfgPath := filepath.Join(sshDir, "config")
		existingBytes, _ := os.ReadFile(cfgPath)
		updated := updateSSHConfigContent(string(existingBytes), block)
		if err := os.WriteFile(cfgPath, []byte(updated), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("updated %s\n", cfgPath)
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

	if action == "proxy" {
		service, rest, err := parseFlagValue(os.Args[3:], "--service")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		if service == "" {
			service = "ssh"
		}
		edgeURL, rest, err := parseFlagValue(rest, "--edge-url")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		domain, _, err := parseFlagValue(rest, "--domain")
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		if domain == "" {
			domain = "openmachine.dev"
		}
		if edgeURL == "" {
			edgeURL = strings.TrimSpace(os.Getenv("OPENMACHINE_EDGE_URL"))
		}
		wsID := normalizeWorkspaceHost(id, domain)
		if edgeURL != "" {
			err = runProxyEdge(edgeURL, wsID, service, strings.TrimSpace(os.Getenv("OPENMACHINE_EDGE_TOKEN")), os.Stdin, os.Stdout)
		} else {
			err = runProxyLocal(sock, client, wsID, service, os.Stdin, os.Stdout)
		}
		if err != nil && err != io.EOF {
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
		cfgPath, _, parseErr := parseFlagValue(os.Args[3:], "--config")
		if parseErr != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", parseErr)
			os.Exit(1)
		}
		resp, err = postStartWorkspace(client, id, cfgPath)
	case "status":
		resp, err = client.Get(fmt.Sprintf("http://localhost/v1/workspaces/%s", id))
	case "keep-alive":
		resp, err = client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/keep-alive", id), "application/json", nil)
	case "upgrade":
		resp, err = client.Post(fmt.Sprintf("http://localhost/v1/workspaces/%s/upgrade", id), "application/json", nil)
	case "config":
		filePath, _, parseErr := parseFlagValue(os.Args[3:], "--file")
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
	case "desktop":
		localAddr := "127.0.0.1:5900"
		if len(os.Args) >= 4 {
			localAddr = os.Args[3]
		}
		payload := fmt.Sprintf(`{"local_addr":%q,"service":"desktop"}`, localAddr)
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

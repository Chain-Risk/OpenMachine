package main

import (
"bytes"
"context"
"fmt"
"io"
"net"
"net/http"
"os"
"path/filepath"
)

func main() {
if len(os.Args) < 3 {
fmt.Fprintf(os.Stderr, "usage: openmachine <start|hibernate|status|forward> <workspace-id> [local_addr]\n")
os.Exit(1)
}
action, id := os.Args[1], os.Args[2]
sock := filepath.Join(os.TempDir(), "openmachine-hostd.sock")

client := &http.Client{
Transport: &http.Transport{
DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
var d net.Dialer
return d.DialContext(ctx, "unix", sock)
},
},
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

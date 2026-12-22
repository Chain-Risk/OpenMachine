package wsutil

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opcodeBinary = 0x2
	opcodeClose  = 0x8
	opcodePing   = 0x9
	opcodePong   = 0xA
)

// MaxFrameBytes bounds a single WebSocket payload to prevent unbounded allocations.
const MaxFrameBytes = 16 << 20

// Conn wraps an RFC 6455 WebSocket connection for binary stream tunneling.
type Conn struct {
	netConn net.Conn
	br      *bufio.Reader
	wmu     sync.Mutex
	client  bool
}

func computeAccept(key string) string {
	h := sha1.New()
	_, _ = h.Write([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// Upgrade upgrades an incoming HTTP request to an RFC 6455 WebSocket connection.
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return nil, fmt.Errorf("missing Upgrade: websocket header")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, fmt.Errorf("missing Sec-WebSocket-Key header")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, fmt.Errorf("response writer does not support hijacking")
	}
	netConn, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	accept := computeAccept(key)
	resp := fmt.Sprintf("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if _, err := netConn.Write([]byte(resp)); err != nil {
		_ = netConn.Close()
		return nil, err
	}
	return &Conn{netConn: netConn, br: brw.Reader, client: false}, nil
}

// Dial connects to a ws:// or wss:// URL and performs an RFC 6455 client handshake.
func Dial(rawURL string, headers http.Header) (*Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	addr := u.Host
	if !strings.Contains(addr, ":") {
		if u.Scheme == "wss" {
			addr += ":443"
		} else {
			addr += ":80"
		}
	}
	var nc net.Conn
	switch u.Scheme {
	case "ws":
		nc, err = net.Dial("tcp", addr)
	case "wss":
		nc, err = tls.Dial("tcp", addr, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()})
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}

	keyBytes := make([]byte, 16)
	_, _ = rand.Read(keyBytes)
	key := base64.StdEncoding.EncodeToString(keyBytes)

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&req, "Host: %s\r\n", u.Host)
	req.WriteString("Upgrade: websocket\r\n")
	req.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&req, "Sec-WebSocket-Key: %s\r\n", key)
	req.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		for _, v := range vals {
			fmt.Fprintf(&req, "%s: %s\r\n", k, v)
		}
	}
	req.WriteString("\r\n")

	if _, err := nc.Write([]byte(req.String())); err != nil {
		_ = nc.Close()
		return nil, err
	}
	br := bufio.NewReader(nc)
	httpResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = nc.Close()
		return nil, err
	}
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusSwitchingProtocols {
		_ = nc.Close()
		return nil, fmt.Errorf("websocket handshake failed: %s", httpResp.Status)
	}
	if httpResp.Header.Get("Sec-WebSocket-Accept") != computeAccept(key) {
		_ = nc.Close()
		return nil, errors.New("websocket handshake returned invalid Sec-WebSocket-Accept")
	}
	return &Conn{netConn: nc, br: br, client: true}, nil
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()

	header := make([]byte, 0, 14)
	header = append(header, 0x80|opcode) // FIN=1

	var maskBit byte
	if c.client {
		maskBit = 0x80
	}
	length := len(payload)
	switch {
	case length < 126:
		header = append(header, maskBit|byte(length))
	case length <= 65535:
		header = append(header, maskBit|126, byte(length>>8), byte(length))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(length))
		header = append(header, maskBit|127)
		header = append(header, ext[:]...)
	}

	var frame []byte
	if c.client {
		var maskKey [4]byte
		_, _ = rand.Read(maskKey[:])
		header = append(header, maskKey[:]...)
		frame = make([]byte, len(header)+len(payload))
		copy(frame, header)
		for i, b := range payload {
			frame[len(header)+i] = b ^ maskKey[i%4]
		}
	} else {
		frame = make([]byte, len(header)+len(payload))
		copy(frame, header)
		copy(frame[len(header):], payload)
	}
	_, err := c.netConn.Write(frame)
	return err
}

// WriteBinary sends a binary WebSocket message.
func (c *Conn) WriteBinary(data []byte) error {
	return c.writeFrame(opcodeBinary, data)
}

// ReadMessage reads the next data frame payload, transparently handling ping/pong/close control frames.
func (c *Conn) ReadMessage() ([]byte, error) {
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		opcode := hdr[0] & 0x0F
		masked := hdr[1]&0x80 != 0
		length := uint64(hdr[1] & 0x7F)
		switch length {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			length = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			length = binary.BigEndian.Uint64(ext[:])
		}
		if length > MaxFrameBytes {
			return nil, fmt.Errorf("websocket frame too large: %d bytes", length)
		}

		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}

		switch opcode {
		case opcodePing:
			_ = c.writeFrame(opcodePong, payload)
		case opcodePong:
		case opcodeClose:
			_ = c.writeFrame(opcodeClose, nil)
			return nil, io.EOF
		default:
			return payload, nil
		}
	}
}

// Close sends a close frame and closes the underlying connection.
func (c *Conn) Close() error {
	_ = c.writeFrame(opcodeClose, nil)
	return c.netConn.Close()
}

// Bridge bidirectionally copies bytes between a WebSocket connection and a raw stream.
func Bridge(ws *Conn, stream io.ReadWriteCloser) error {
	errCh := make(chan error, 2)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := stream.Read(buf)
			if n > 0 {
				if wErr := ws.WriteBinary(buf[:n]); wErr != nil {
					errCh <- wErr
					return
				}
			}
			if err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		for {
			data, err := ws.ReadMessage()
			if err != nil {
				errCh <- err
				return
			}
			if _, wErr := stream.Write(data); wErr != nil {
				errCh <- wErr
				return
			}
		}
	}()
	err := <-errCh
	_ = ws.Close()
	_ = stream.Close()
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

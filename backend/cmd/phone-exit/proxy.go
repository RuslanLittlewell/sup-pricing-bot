package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// handshakeTimeout bounds how long a client may take to say where it wants to go.
const handshakeTimeout = 20 * time.Second

// proxyServer speaks SOCKS5 and HTTP proxying on the same port, always with a password.
// The bot needs both: it checks that a proxy is alive over SOCKS5 but sends the browsers
// through HTTP CONNECT (see proxypool.PickedProxy.HTTPURL).
type proxyServer struct {
	user, password string
	dial           func(ctx context.Context, network, address string) (net.Conn, error)
}

func (s *proxyServer) serve(conn net.Conn) {
	defer conn.Close()
	// Tunnel connections don't support deadlines, so a stalled handshake is closed instead.
	handshake := time.AfterFunc(handshakeTimeout, func() { conn.Close() })
	defer handshake.Stop()

	reader := bufio.NewReader(conn)
	first, err := reader.Peek(1)
	if err != nil {
		return
	}
	if first[0] == 5 {
		s.serveSOCKS(conn, reader, handshake)
	} else {
		s.serveHTTP(conn, reader, handshake)
	}
}

func (s *proxyServer) authorized(user, password string) bool {
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(s.user))
	passwordOK := subtle.ConstantTimeCompare([]byte(password), []byte(s.password))
	return userOK&passwordOK == 1
}

func (s *proxyServer) connect(address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), handshakeTimeout)
	defer cancel()
	return s.dial(ctx, "tcp", address)
}

func (s *proxyServer) serveHTTP(conn net.Conn, reader *bufio.Reader, handshake *time.Timer) {
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	user, password, _ := parseProxyAuth(req.Header.Get("Proxy-Authorization"))
	if !s.authorized(user, password) {
		fmt.Fprint(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"phone\"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	handshake.Stop()

	if req.Method == http.MethodConnect {
		target, err := s.connect(req.Host)
		if err != nil {
			fmt.Fprint(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			return
		}
		fmt.Fprint(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		pipe(conn, reader, target)
		return
	}

	// Plain http:// pages arrive as a request for the full URL instead of a CONNECT.
	if req.URL.Host == "" {
		fmt.Fprint(conn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	req.RequestURI = ""
	req.Header.Del("Proxy-Authorization")
	req.Header.Del("Proxy-Connection")
	transport := &http.Transport{DialContext: s.dial, DisableKeepAlives: true, DisableCompression: true}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		fmt.Fprint(conn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	defer resp.Body.Close()
	resp.Close = true
	_ = resp.Write(conn)
}

func parseProxyAuth(header string) (user, password string, ok bool) {
	encoded, ok := strings.CutPrefix(header, "Basic ")
	if !ok {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", false
	}
	return strings.Cut(string(decoded), ":")
}

// SOCKS5 reply codes (RFC 1928).
const (
	socksOK                 = 0
	socksHostUnreachable    = 4
	socksCommandUnsupported = 7
)

func (s *proxyServer) serveSOCKS(conn net.Conn, reader *bufio.Reader, handshake *time.Timer) {
	if err := s.socksAuth(conn, reader); err != nil {
		return
	}
	reply := func(code byte) {
		_, _ = conn.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	}
	command, address, err := readSOCKSRequest(reader)
	if err != nil {
		return
	}
	handshake.Stop()
	if command != 1 { // CONNECT
		reply(socksCommandUnsupported)
		return
	}
	target, err := s.connect(address)
	if err != nil {
		reply(socksHostUnreachable)
		return
	}
	reply(socksOK)
	pipe(conn, reader, target)
}

// socksAuth accepts only the username/password method (RFC 1929).
func (s *proxyServer) socksAuth(conn net.Conn, reader *bufio.Reader) error {
	const methodPassword, methodNone = 2, 0xff

	header := make([]byte, 2) // version, number of methods
	if _, err := io.ReadFull(reader, header); err != nil {
		return err
	}
	methods := make([]byte, header[1])
	if _, err := io.ReadFull(reader, methods); err != nil {
		return err
	}
	if !strings.Contains(string(methods), string(rune(methodPassword))) {
		_, _ = conn.Write([]byte{5, methodNone})
		return errors.New("client does not offer password authentication")
	}
	if _, err := conn.Write([]byte{5, methodPassword}); err != nil {
		return err
	}

	if _, err := reader.ReadByte(); err != nil { // subnegotiation version
		return err
	}
	user, err := readSOCKSString(reader)
	if err != nil {
		return err
	}
	password, err := readSOCKSString(reader)
	if err != nil {
		return err
	}
	if !s.authorized(user, password) {
		_, _ = conn.Write([]byte{1, 1})
		return errors.New("wrong password")
	}
	_, err = conn.Write([]byte{1, 0})
	return err
}

func readSOCKSRequest(reader *bufio.Reader) (command byte, address string, err error) {
	header := make([]byte, 4) // version, command, reserved, address type
	if _, err := io.ReadFull(reader, header); err != nil {
		return 0, "", err
	}
	var host string
	switch header[3] {
	case 1, 4: // IPv4, IPv6
		ip := make(net.IP, map[byte]int{1: net.IPv4len, 4: net.IPv6len}[header[3]])
		if _, err := io.ReadFull(reader, ip); err != nil {
			return 0, "", err
		}
		host = ip.String()
	case 3: // domain name
		if host, err = readSOCKSString(reader); err != nil {
			return 0, "", err
		}
	default:
		return 0, "", errors.New("unknown address type")
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(reader, port); err != nil {
		return 0, "", err
	}
	return header[1], net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port)))), nil
}

func readSOCKSString(reader *bufio.Reader) (string, error) {
	length, err := reader.ReadByte()
	if err != nil {
		return "", err
	}
	value := make([]byte, length)
	_, err = io.ReadFull(reader, value)
	return string(value), err
}

// pipe copies in both directions until both sides are done. clientReader may already hold
// bytes the client sent right after its request.
func pipe(client net.Conn, clientReader io.Reader, target net.Conn) {
	defer target.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(target, clientReader)
		closeWrite(target)
	}()
	_, _ = io.Copy(client, target)
	closeWrite(client)
	// The target has finished answering; a client that keeps its side open must not hold
	// the connection forever.
	select {
	case <-done:
	case <-time.After(time.Minute):
	}
}

func closeWrite(conn net.Conn) {
	if c, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = c.CloseWrite()
		return
	}
	_ = conn.Close()
}

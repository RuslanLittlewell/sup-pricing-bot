package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	xproxy "golang.org/x/net/proxy"
)

func startProxy(t *testing.T, dial func(context.Context, string, string) (net.Conn, error)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	server := &proxyServer{user: "phone", password: "secret", dial: dial}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go server.serve(conn)
		}
	}()
	return listener.Addr().String()
}

func socksTransport(t *testing.T, address, password string) *http.Transport {
	t.Helper()
	dialer, err := xproxy.SOCKS5("tcp", address, &xproxy.Auth{User: "phone", Password: password}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Transport{DialContext: dialer.(xproxy.ContextDialer).DialContext}
}

func httpTransport(address, password string) *http.Transport {
	return &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: address, User: url.UserPassword("phone", password)})}
}

func fetch(transport *http.Transport, target string) (int, string, error) {
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Get(target)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

func TestProxyForwards(t *testing.T) {
	page := strings.Repeat("price ", 50_000)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("the proxy password was sent to the target site")
		}
		io.WriteString(w, page)
	})
	plain := httptest.NewServer(handler)
	defer plain.Close()
	secure := httptest.NewTLSServer(handler)
	defer secure.Close()
	address := startProxy(t, (&net.Dialer{}).DialContext)

	for name, transport := range map[string]*http.Transport{"socks5": socksTransport(t, address, "secret"), "http": httpTransport(address, "secret")} {
		transport.TLSClientConfig = secure.Client().Transport.(*http.Transport).TLSClientConfig
		for _, target := range []string{plain.URL, secure.URL} {
			if status, body, err := fetch(transport, target); err != nil || status != 200 || body != page {
				t.Errorf("%s %s: status %d, %d bytes, err %v", name, target, status, len(body), err)
			}
		}
	}
}

func TestProxyRequiresPassword(t *testing.T) {
	address := startProxy(t, func(context.Context, string, string) (net.Conn, error) {
		t.Error("connected without a valid password")
		return nil, io.EOF
	})
	if status, _, err := fetch(httpTransport(address, "wrong"), "http://shop.example/"); err != nil || status != http.StatusProxyAuthRequired {
		t.Errorf("http: status %d, err %v; want 407", status, err)
	}
	if _, _, err := fetch(httpTransport(address, "wrong"), "https://shop.example/"); err == nil {
		t.Error("http CONNECT accepted a wrong password")
	}
	if _, _, err := fetch(socksTransport(t, address, "wrong"), "http://shop.example/"); err == nil {
		t.Error("socks5 accepted a wrong password")
	}
}

func TestProxyRefusesHomeNetwork(t *testing.T) {
	router := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("reached a private address")
	}))
	defer router.Close()
	address := startProxy(t, newDialer().DialContext)
	for _, target := range []string{router.URL, "http://192.168.1.1/", "http://[::ffff:192.168.1.1]/"} {
		if status, _, err := fetch(httpTransport(address, "secret"), target); err != nil || status != http.StatusBadGateway {
			t.Errorf("http %s: status %d, err %v; want 502", target, status, err)
		}
		if _, _, err := fetch(socksTransport(t, address, "secret"), target); err == nil {
			t.Errorf("socks5 %s: connected", target)
		}
	}
}

func TestForward(t *testing.T) {
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		conn, err := target.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go forward(listener, target.Addr().String())

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	_ = conn.(*net.TCPConn).CloseWrite()
	if got, err := io.ReadAll(conn); err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v; want the bytes echoed back", got, err)
	}
}

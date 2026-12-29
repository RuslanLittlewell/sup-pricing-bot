// Command phone-exit turns the owner's Android phone into a proxy for the bot, so stores
// see requests coming from the phone's home internet connection instead of a data center.
//
// The phone can't be reached from outside, so it connects out: it opens an SSH connection
// to the phone-gateway container on the server and asks it to listen on :1080. Whatever
// the bot sends to that port arrives here through the tunnel and goes out from the phone.
// The same connection carries the owner's own SSH sessions to the phone.
// See phone-proxy/README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/littlewell/price-tracker/internal/security"
)

// listenAddress is what phone-proxy/sshd_config permits and the bot's proxy pool dials.
const listenAddress = "0.0.0.0:1080"

// The phone's own SSH server and where the gateway offers it, so the owner can log in away
// from home. Without an SSH server on the phone, connections there are simply closed.
const (
	sshListenAddress = "0.0.0.0:8022"
	sshTarget        = "127.0.0.1:8022"
)

func main() {
	gateway := mustEnv("GATEWAY")
	sshConfig, err := newSSHConfig(mustEnv("GATEWAY_HOST_KEY"), mustEnv("KEY_FILE"))
	if err != nil {
		log.Fatal(err)
	}
	server := &proxyServer{
		user:     mustEnv("PROXY_USER"),
		password: mustEnv("PROXY_PASSWORD"),
		dial:     newDialer().DialContext,
	}

	const minDelay, maxDelay = 2 * time.Second, time.Minute
	delay := minDelay
	for {
		started := time.Now()
		err := runTunnel(gateway, sshConfig, server)
		if time.Since(started) > maxDelay {
			delay = minDelay
		}
		log.Printf("disconnected: %v; reconnecting in %s", err, delay)
		time.Sleep(delay)
		delay = min(delay*2, maxDelay)
	}
}

func mustEnv(key string) string {
	value := os.Getenv(key)
	if value == "" {
		log.Fatalf("%s is not set", key)
	}
	return value
}

func newSSHConfig(hostKey, keyFile string) (*ssh.ClientConfig, error) {
	pinned, _, _, _, err := ssh.ParseAuthorizedKey([]byte(hostKey))
	if err != nil {
		return nil, fmt.Errorf("parse GATEWAY_HOST_KEY: %w", err)
	}
	pem, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(pem)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", keyFile, err)
	}
	return &ssh.ClientConfig{
		User:            "phone",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(pinned),
		Timeout:         15 * time.Second,
	}, nil
}

// newDialer returns the dialer for the targets the bot asks for. Those URLs come from the
// bot's users, so it refuses private addresses: nobody should reach the router or other
// devices on the phone's Wi-Fi. The check runs on the resolved IP, which also covers
// domains pointing at a private address.
func newDialer() *net.Dialer {
	// Android has no /etc/resolv.conf, which is where Go looks for DNS servers.
	servers := []string{"1.1.1.1:53", "8.8.8.8:53"}
	var next atomic.Uint32
	return &net.Dialer{
		Timeout: 15 * time.Second,
		Control: security.SafeDialControl,
		Resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, servers[int(next.Add(1))%len(servers)])
			},
		},
	}
}

// runTunnel serves the proxy through one SSH connection until it breaks.
func runTunnel(gateway string, sshConfig *ssh.ClientConfig, server *proxyServer) error {
	client, err := ssh.Dial("tcp", gateway, sshConfig)
	if err != nil {
		return err
	}
	defer client.Close()

	listener, err := client.Listen("tcp", listenAddress)
	if err != nil {
		// Usually the previous connection, which the gateway hasn't noticed is gone yet.
		return fmt.Errorf("gateway refused to listen: %w", err)
	}
	defer listener.Close()
	log.Printf("connected to %s", gateway)

	// Not worth losing the proxy over: a gateway set up earlier doesn't permit this port.
	if sshListener, err := client.Listen("tcp", sshListenAddress); err != nil {
		log.Printf("no SSH through the gateway: %v", err)
	} else {
		defer sshListener.Close()
		go forward(sshListener, sshTarget)
	}

	// A phone switching networks leaves a connection that looks alive but goes nowhere.
	go func() {
		for {
			time.Sleep(30 * time.Second)
			if err := ping(client); err != nil {
				client.Close()
				return
			}
		}
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		go server.serve(conn)
	}
}

// forward passes every connection to one fixed address until the listener closes.
func forward(listener net.Listener, target string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			targetConn, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				return
			}
			pipe(conn, conn, targetConn)
		}()
	}
}

func ping(client *ssh.Client) error {
	reply := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		reply <- err
	}()
	select {
	case err := <-reply:
		return err
	case <-time.After(20 * time.Second):
		return errors.New("keepalive timed out")
	}
}

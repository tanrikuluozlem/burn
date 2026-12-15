package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/option"
)

// errNonLoopback reports an attempt to leave the machine. Offline tests install
// a transport that cannot dial anything else, so a test that accidentally
// reached the real API would fail rather than succeed quietly.
var errNonLoopback = errors.New("blocked: non-loopback address")

func loopbackDialer() func(context.Context, string, string) (net.Conn, error) {
	var d net.Dialer
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", errNonLoopback, addr)
		}
		// Only a literal loopback address is accepted. A hostname is refused
		// outright rather than resolved, so the guard never performs a DNS
		// lookup and cannot be steered by one.
		ip := net.ParseIP(host)
		if ip == nil {
			return nil, fmt.Errorf("%w: %s is not a literal address", errNonLoopback, host)
		}
		if !ip.IsLoopback() {
			return nil, fmt.Errorf("%w: %s", errNonLoopback, ip)
		}
		// Dial the address that was validated, so nothing is resolved again
		// between the check and the connection.
		return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
}

// loopbackOnly returns a client option that physically prevents the SDK from
// opening a connection to anything but this machine.
func loopbackOnly(t *testing.T) option.RequestOption {
	t.Helper()
	return option.WithHTTPClient(&http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{DialContext: loopbackDialer()},
	})
}

func TestLoopbackTransportRejectsOutboundAddresses(t *testing.T) {
	dial := loopbackDialer()
	for _, addr := range []string{
		"api.anthropic.com:443",
		"example.com:80",
		"8.8.8.8:53",
		"169.254.169.254:80",        // cloud metadata
		"localhost:80",              // a name, even one that resolves to loopback
		"[2001:4860:4860::8888]:53", // public IPv6
		"no-port",
	} {
		if _, err := dial(context.Background(), "tcp", addr); !errors.Is(err, errNonLoopback) {
			t.Errorf("dialling %s produced %v, want errNonLoopback", addr, err)
		}
	}
}

func TestLoopbackTransportAcceptsLiteralLoopbackForms(t *testing.T) {
	dial := loopbackDialer()
	for _, addr := range []string{"127.0.0.1:1", "127.0.0.53:1", "[::1]:1"} {
		// Nothing listens on these, so the dial is bounded; what matters is
		// that it fails on the connection rather than on the loopback check.
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		_, err := dial(ctx, "tcp", addr)
		cancel()
		if errors.Is(err, errNonLoopback) {
			t.Errorf("%s was rejected as non-loopback", addr)
		}
	}
}

func TestLoopbackTransportAllowsLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error = %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			conn.Close()
		}
	}()

	conn, err := loopbackDialer()(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("loopback dial was blocked: %v", err)
	}
	conn.Close()
}

func TestAdapterCannotLeaveTheMachine(t *testing.T) {
	m := NewAnthropicModel("test-key", loopbackOnly(t))
	_, err := m.Complete(context.Background(), Request{
		Messages: []Message{userMessage(textBlock("hi"))}, MaxOutputTokens: 10,
	})
	if err == nil {
		t.Fatal("a request to the default endpoint succeeded")
	}
	if !errors.Is(err, errNonLoopback) {
		t.Errorf("error = %v, want one matching errNonLoopback", err)
	}
}

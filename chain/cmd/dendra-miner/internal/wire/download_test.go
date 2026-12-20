package wire

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestDownloadTransportKeepsWireChecks(t *testing.T) {
	client := NetworkDownloadClient()
	if _, ok := client.Transport.(checked); !ok {
		t.Fatal("download transport bypasses the wire check")
	}
	req, err := http.NewRequest(http.MethodGet, "http://192.0.2.1/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(req); !errors.Is(err, ErrClearRemote) {
		t.Fatalf("clear remote request: %v", err)
	}
	if err := client.CheckRedirect(req, []*http.Request{req}); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("automatic redirect policy: %v", err)
	}
}

func TestDownloadTransportUsesWireProxy(t *testing.T) {
	// ProxyFromEnvironment caches its settings for the process.
	const child = "DENDRA_WIRE_PROXY_TEST"
	if os.Getenv(child) != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestDownloadTransportUsesWireProxy$")
		cmd.Env = []string{child + "=1", "HTTPS_PROXY=http://proxy.invalid", "HTTP_PROXY=http://plain-proxy.invalid", "NO_PROXY=bypass.invalid"}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("proxy test: %v\n%s", err, output)
		}
		return
	}
	client := NetworkDownloadClient()
	transport := client.Transport.(checked).base.(downloadTransport).base
	if transport.Proxy == nil || reflect.ValueOf(transport.Proxy).Pointer() != reflect.ValueOf(tlsOnlyProxy).Pointer() {
		t.Fatal("download transport does not use the wire HTTPS proxy rule")
	}
	for _, address := range []string{"https://bypass.invalid/file", "http://clear.invalid/file"} {
		req, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if proxy, err := transport.Proxy(req); proxy != nil || err != nil {
			t.Fatalf("%s goes through %v: %v", address, proxy, err)
		}
	}
	var status int
	transport.DialContext = func(_ context.Context, _, address string) (net.Conn, error) {
		if address != "proxy.invalid:80" {
			t.Errorf("dialled %q, want the proxy", address)
			return nil, errors.New("unexpected address")
		}
		local, peer := net.Pipe()
		go func() {
			defer peer.Close()
			req, err := http.ReadRequest(bufio.NewReader(peer))
			if err != nil {
				t.Error(err)
				return
			}
			if req.Method != http.MethodConnect || req.Host != "registry.invalid:443" {
				t.Errorf("proxy received %s %s", req.Method, req.Host)
			}
			_, _ = fmt.Fprintf(peer, "HTTP/1.1 %d proxy-capability\r\nContent-Length: 0\r\n\r\n", status)
		}()
		return local, nil
	}
	req, err := http.NewRequest(http.MethodGet, "https://registry.invalid/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		status  int
		gesture string
	}{
		{http.StatusProxyAuthRequired, "proxy authentication"},
		{http.StatusBadGateway, "check that the proxy can reach the model source"},
	} {
		status = test.status
		_, err = client.Do(req)
		if !errors.Is(err, ErrDownloadProxy) || !strings.Contains(err.Error(), fmt.Sprintf("HTTP status %d", status)) ||
			!strings.Contains(err.Error(), "HTTPS_PROXY") || !strings.Contains(err.Error(), "NO_PROXY") ||
			!strings.Contains(err.Error(), test.gesture) || strings.Contains(err.Error(), "proxy-capability") ||
			(status == http.StatusBadGateway && strings.Contains(err.Error(), "tunnel")) {
			t.Errorf("proxy refusal for %d: %v", status, err)
		}
	}
	disconnected := NetworkDownloadClient()
	disconnected.Transport.(checked).base.(downloadTransport).base.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("fake dial failure")
	}
	if _, err := disconnected.Do(req); !errors.Is(err, ErrDownloadProxy) {
		t.Fatalf("proxy connection failure: %v", err)
	}
}

func TestDownloadTransportDistinguishesConnectAndOrigin(t *testing.T) {
	const child = "DENDRA_WIRE_TUNNEL_TEST"
	if os.Getenv(child) != "1" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestDownloadTransportDistinguishesConnectAndOrigin$")
		cmd.Env = []string{child + "=1", "HTTPS_PROXY=http://proxy.invalid"}
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("proxy tunnel test: %v\n%s", err, output)
		}
		return
	}
	for _, established := range []bool{false, true} {
		client := NetworkDownloadClient()
		transport := client.Transport.(checked).base.(downloadTransport).base
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			local, peer := net.Pipe()
			go func() {
				defer peer.Close()
				if _, err := http.ReadRequest(bufio.NewReader(peer)); err != nil {
					t.Error(err)
					return
				}
				if established {
					_, _ = io.WriteString(peer, "HTTP/1.1 200 Connection established\r\n\r\n")
					// Read the TLS client hello before closing the origin side of the tunnel.
					_, _ = peer.Read(make([]byte, 4096))
				}
			}()
			return local, nil
		}
		_, err := client.Get("https://registry.invalid/file")
		if err == nil || errors.Is(err, ErrDownloadProxy) == established {
			t.Errorf("CONNECT completed %t: %v", established, err)
		}
		if established && !errors.Is(err, io.EOF) {
			t.Errorf("origin interruption lost its cause: %v", err)
		}
	}
}

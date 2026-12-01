package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
)

// fakeIGD is an Internet gateway device on this machine's loopback: a UDP responder that answers the search with the
// description's address, and an HTTP server for the description and the control point.
type fakeIGD struct {
	t        *testing.T
	udp      *net.UDPConn
	http     *httptest.Server
	searches atomic.Int32
	requests atomic.Int32
	location string // the `LOCATION` the responder answers; "" is the description of the server
	external string // the address GetExternalIPAddress answers
	addFault int    // a UPnP error code AddPortMapping answers; 0 forwards
	control  string // the controlURL of the description
	added    atomic.Value
}

func newFakeIGD(t *testing.T) *fakeIGD {
	f := &fakeIGD{t: t, external: "203.0.113.9", control: "/ctl/IPConn"}
	f.http = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.http.Close)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f.udp = conn
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			msg := string(buf[:n])
			if !strings.HasPrefix(msg, "M-SEARCH * HTTP/1.1\r\n") || !strings.Contains(msg, "MAN: \"ssdp:discover\"") ||
				!strings.Contains(msg, "ST: urn:schemas-upnp-org:device:InternetGatewayDevice:") {
				continue
			}
			f.searches.Add(1)
			loc := f.location
			if loc == "" {
				loc = f.http.URL + "/desc.xml"
			}
			_, _ = conn.WriteToUDP([]byte("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=120\r\nST: upnp:rootdevice\r\nLOCATION: "+loc+"\r\n\r\n"), from)
		}
	}()
	return f
}

func (f *fakeIGD) serve(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	switch {
	case r.Method == "GET" && r.URL.Path == "/desc.xml":
		fmt.Fprintf(w, `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
<serviceList><service><serviceType>urn:schemas-upnp-org:service:Layer3Forwarding:1</serviceType><controlURL>/ctl/L3F</controlURL></service></serviceList>
<deviceList><device><deviceType>urn:schemas-upnp-org:device:WANDevice:1</deviceType><deviceList><device>
<deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:1</deviceType>
<serviceList><service><serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType><controlURL>%s</controlURL></service></serviceList>
</device></deviceList></device></deviceList></device></root>`, f.control)
	case r.Method == "POST" && r.URL.Path == "/ctl/IPConn":
		b, _ := io.ReadAll(r.Body)
		action := r.Header.Get("SOAPAction")
		switch action {
		case `"urn:schemas-upnp-org:service:WANIPConnection:1#AddPortMapping"`:
			if f.addFault != 0 {
				w.WriteHeader(500)
				fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>Fault</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, f.addFault)
				return
			}
			f.added.Store(string(b))
			fmt.Fprint(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:AddPortMappingResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"/></s:Body></s:Envelope>`)
		case `"urn:schemas-upnp-org:service:WANIPConnection:1#GetExternalIPAddress"`:
			fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetExternalIPAddressResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"><NewExternalIPAddress>%s</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`, f.external)
		default:
			w.WriteHeader(500)
		}
	default:
		http.NotFound(w, r)
	}
}

// gateway is the verb's gateway pointed at the fake: its search to the responder, the loopback taken as this network.
func (f *fakeIGD) gateway() *upnpGateway {
	g := newUPnPGateway()
	g.group = f.udp.LocalAddr().String()
	g.allow = func(ip net.IP) bool { return ip.IsLoopback() }
	g.localFor = func(net.IP) (net.IP, error) { return net.IPv4(192, 168, 1, 23), nil }
	g.wait = 300 * time.Millisecond
	return g
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestUPnPForwardsThePortAndReadsTheExternalAddress(t *testing.T) {
	f := newFakeIGD(t)
	r := upnpDecide(envOf(map[string]string{"DENDRA_UPNP": "on"}), f.gateway(), nodeP2PPort)
	if r.State != upnpMapped || r.ExternalAddress != "203.0.113.9:26656" {
		t.Fatalf("%+v", r)
	}
	added, _ := f.added.Load().(string)
	for _, want := range []string{"<NewExternalPort>26656</NewExternalPort>", "<NewInternalPort>26656</NewInternalPort>",
		"<NewProtocol>TCP</NewProtocol>", "<NewInternalClient>" + testaddr.Host("192.168.1.0/24", 23) + "</NewInternalClient>", "<NewEnabled>1</NewEnabled>",
		"<NewLeaseDuration>0</NewLeaseDuration>", `xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"`} {
		if !strings.Contains(added, want) {
			t.Fatalf("the request lacks %s:\n%s", want, added)
		}
	}
}

// No request at all when UPnP is not on, or when Windows forwards the port: not a search, not a description.
func TestUPnPOffMakesNoRequest(t *testing.T) {
	f := newFakeIGD(t)
	for _, env := range []map[string]string{
		{"DENDRA_UPNP": "off"},
		{},
		{"DENDRA_UPNP": "yes"},
		{"DENDRA_UPNP": "on", "DENDRA_WINDOWS_PORT_FORWARD": "nat"},
		{"DENDRA_UPNP": "on", "DENDRA_WINDOWS_PORT_FORWARD": "mirrored"},
	} {
		r := upnpDecide(envOf(env), f.gateway(), nodeP2PPort)
		if r.State != upnpOff || r.Why == "" || r.ExternalAddress != "" {
			t.Fatalf("%v: %+v", env, r)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if f.searches.Load() != 0 || f.requests.Load() != 0 {
		t.Fatalf("%d searches and %d requests with UPnP off", f.searches.Load(), f.requests.Load())
	}
}

// A failure is a result with its reason, never a stop: a port taken, a gateway behind another NAT, a description that
// sends elsewhere, an answer from outside this network, no gateway at all.
func TestUPnPFailuresAreClearLines(t *testing.T) {
	on := envOf(map[string]string{"DENDRA_UPNP": "on"})
	for _, c := range []struct {
		name string
		edit func(f *fakeIGD, g *upnpGateway)
		why  string
	}{
		{"the port is forwarded to another machine", func(f *fakeIGD, _ *upnpGateway) { f.addFault = 718 }, "another machine"},
		{"the gateway refuses", func(f *fakeIGD, _ *upnpGateway) { f.addFault = 606 }, "606"},
		{"a second NAT", func(f *fakeIGD, _ *upnpGateway) { f.external = testaddr.Host("192.168.0.0/24", 1) }, "not public"},
		{"carrier NAT", func(f *fakeIGD, _ *upnpGateway) { f.external = testaddr.Host("100.72.1.0/24", 1) }, "not public"},
		{"no external address", func(f *fakeIGD, _ *upnpGateway) { f.external = "" }, "not an IPv4 address"},
		{"a control point on another host", func(f *fakeIGD, _ *upnpGateway) { f.control = "http://192.0.2.1/ctl/IPConn" }, "not an http address of the gateway"},
		{"a description on another host", func(f *fakeIGD, _ *upnpGateway) { f.location = "http://192.0.2.1:80/desc.xml" }, "not an http address of the gateway"},
		{"an answer from outside this network", func(_ *fakeIGD, g *upnpGateway) { g.allow = func(net.IP) bool { return false } }, "not an address of this network"},
	} {
		f := newFakeIGD(t)
		g := f.gateway()
		c.edit(f, g)
		r := upnpDecide(on, g, nodeP2PPort)
		if r.State != upnpFailed || r.ExternalAddress != "" || !strings.Contains(r.Why, c.why) || !strings.Contains(r.Why, "the node runs") {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
	// No gateway: the search goes to a port nobody answers on.
	silent, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	g := newUPnPGateway()
	g.group, g.wait = silent.LocalAddr().String(), 300*time.Millisecond
	if r := upnpDecide(on, g, nodeP2PPort); r.State != upnpFailed || !strings.Contains(r.Why, "no UPnP gateway answered") {
		t.Fatalf("no gateway: %+v", r)
	}
}

// The verb writes its result where node-init reads it, and ends with 0 whatever the gateway said.
func TestUPnPVerbWritesItsResult(t *testing.T) {
	out := filepath.Join(t.TempDir(), "upnp.json")
	if err := os.WriteFile(out, []byte(`{"state":"mapped","external_address":"203.0.113.9:26656"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_UPNP", "off")
	t.Setenv("DENDRA_WINDOWS_PORT_FORWARD", "")
	if rc := upnpCLI([]string{"--out", out}); rc != exitStopped {
		t.Fatalf("exit %d", rc)
	}
	r, ok := readUPnPResult(out)
	if !ok || r.State != upnpOff {
		t.Fatalf("an older result outlived the run: %+v", r)
	}
	b, _ := os.ReadFile(out)
	var doc map[string]any
	if json.Unmarshal(b, &doc) != nil || doc["state"] != "off" {
		t.Fatalf("%s", b)
	}
	if rc := upnpCLI(nil); rc != exitRefused {
		t.Fatalf("without --out: exit %d", rc)
	}
	if !verbsWithoutNetwork["upnp"] || verbs["upnp"] == nil || verbs["node-init"] == nil || verbsWithoutNetwork["node-init"] {
		t.Fatal("the verbs are not registered as their services run them")
	}
}

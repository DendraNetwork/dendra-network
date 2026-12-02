package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
)

// removeIGD is a gateway that holds a forward: it answers GetSpecificPortMappingEntry with the entry it holds (or a
// UPnP error), and records each DeletePortMapping.
type removeIGD struct {
	*fakeIGD
	client      string // NewInternalClient of the entry it holds
	description string // NewPortMappingDescription of the entry
	entryFault  int    // a UPnP error GetSpecificPortMappingEntry answers (714: no such entry)
	deleteFault int    // a UPnP error DeletePortMapping answers
	deleted     atomic.Value
	deletes     atomic.Int32
}

func newRemoveIGD(t *testing.T) *removeIGD {
	r := &removeIGD{fakeIGD: newFakeIGD(t), client: testaddr.Host("192.168.1.0/24", 23), description: upnpDescription}
	inner := r.http.Config.Handler
	r.http.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		fault := func(code int) {
			w.WriteHeader(500)
			fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>Fault</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code)
		}
		switch q.Header.Get("SOAPAction") {
		case `"urn:schemas-upnp-org:service:WANIPConnection:1#GetSpecificPortMappingEntry"`:
			r.requests.Add(1)
			if r.entryFault != 0 {
				fault(r.entryFault)
				return
			}
			fmt.Fprintf(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetSpecificPortMappingEntryResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"><NewInternalPort>26656</NewInternalPort><NewInternalClient>%s</NewInternalClient><NewEnabled>1</NewEnabled><NewPortMappingDescription>%s</NewPortMappingDescription><NewLeaseDuration>0</NewLeaseDuration></u:GetSpecificPortMappingEntryResponse></s:Body></s:Envelope>`, r.client, r.description)
		case `"urn:schemas-upnp-org:service:WANIPConnection:1#DeletePortMapping"`:
			r.requests.Add(1)
			r.deletes.Add(1)
			b, _ := io.ReadAll(q.Body)
			r.deleted.Store(string(b))
			if r.deleteFault != 0 {
				fault(r.deleteFault)
				return
			}
			fmt.Fprint(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:DeletePortMappingResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1"/></s:Body></s:Envelope>`)
		default:
			inner.ServeHTTP(w, q)
		}
	})
	return r
}

// writeTrace writes the trace of a forward posed on the fake (its gateway is the loopback).
func writeTrace(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "forward.json")
	tr := upnpTrace{Protocol: "TCP", ExternalPort: nodeP2PPort, InternalPort: nodeP2PPort, InternalClient: testaddr.Host("192.168.1.0/24", 23),
		Gateway: "127.0.0.1", Description: upnpDescription}
	b, _ := json.Marshal(tr)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// The pose keeps its trace: the gateway, the external port and the internal client, also when the external address
// is not public (the gateway forwards all the same).
func TestUPnPPoseKeepsItsTrace(t *testing.T) {
	for _, external := range []string{"203.0.113.9", testaddr.Host("192.168.0.0/24", 1)} {
		f := newFakeIGD(t)
		f.external = external
		g := f.gateway()
		upnpDecide(envOf(map[string]string{"DENDRA_UPNP": "on"}), g, nodeP2PPort)
		tr := g.posed
		if tr == nil || tr.ExternalPort != nodeP2PPort || tr.InternalPort != nodeP2PPort || tr.InternalClient != testaddr.Host("192.168.1.0/24", 23) ||
			tr.Gateway != "127.0.0.1" || tr.Protocol != "TCP" || tr.Description != upnpDescription {
			t.Fatalf("external %s: trace %+v", external, tr)
		}
	}
	// A refused forward leaves no trace.
	f := newFakeIGD(t)
	f.addFault = 718
	g := f.gateway()
	upnpDecide(envOf(map[string]string{"DENDRA_UPNP": "on"}), g, nodeP2PPort)
	if g.posed != nil {
		t.Fatalf("a refused forward left a trace: %+v", g.posed)
	}
}

// The verb writes the trace with --trace once the gateway forwards, and leaves an older one when it makes no request.
func TestUPnPVerbWritesTheTrace(t *testing.T) {
	f := newFakeIGD(t)
	old := upnpGatewayFor
	upnpGatewayFor = f.gateway
	t.Cleanup(func() { upnpGatewayFor = old })
	dir := t.TempDir()
	out, trace := filepath.Join(dir, "upnp.json"), filepath.Join(dir, "forward.json")
	t.Setenv("DENDRA_UPNP", "on")
	t.Setenv("DENDRA_WINDOWS_PORT_FORWARD", "")
	if rc := upnpCLI([]string{"--out", out, "--trace", trace}); rc != exitStopped {
		t.Fatalf("exit %d", rc)
	}
	tr, err := readUPnPTrace(trace)
	if err != nil || tr == nil || tr.InternalClient != testaddr.Host("192.168.1.0/24", 23) || tr.ExternalPort != nodeP2PPort {
		t.Fatalf("trace %+v, %v", tr, err)
	}
	t.Setenv("DENDRA_UPNP", "off")
	if rc := upnpCLI([]string{"--out", out, "--trace", trace}); rc != exitStopped || !exists(trace) {
		t.Fatalf("a run that makes no request dropped the trace of the forward it did not remove (exit %d)", rc)
	}
}

func TestUPnPRemoveTakesOffOnlyItsOwnForward(t *testing.T) {
	none := envOf(map[string]string{})
	t.Run("ours: deleted, trace gone, and a second run has nothing to do", func(t *testing.T) {
		r := newRemoveIGD(t)
		p := writeTrace(t, t.TempDir())
		if rc, why := upnpRemove(none, r.gateway(), p); rc != exitStopped || exists(p) {
			t.Fatalf("exit %d (%s), trace kept: %v", rc, why, exists(p))
		}
		d, _ := r.deleted.Load().(string)
		for _, want := range []string{"<NewExternalPort>26656</NewExternalPort>", "<NewProtocol>TCP</NewProtocol>", "<NewRemoteHost></NewRemoteHost>"} {
			if !strings.Contains(d, want) {
				t.Fatalf("the delete lacks %s:\n%s", want, d)
			}
		}
		before := r.requests.Load()
		if rc, _ := upnpRemove(none, r.gateway(), p); rc != exitStopped || r.requests.Load() != before {
			t.Fatalf("second run: exit %d, %d more requests", rc, r.requests.Load()-before)
		}
	})
	t.Run("the entry now forwards to another machine: left in place", func(t *testing.T) {
		r := newRemoveIGD(t)
		r.client = testaddr.Host("192.168.1.0/24", 77)
		p := writeTrace(t, t.TempDir())
		if rc, why := upnpRemove(none, r.gateway(), p); rc != exitStopped || r.deletes.Load() != 0 || exists(p) || !strings.Contains(why, testaddr.Host("192.168.1.0/24", 77)) {
			t.Fatalf("exit %d (%s), %d deletes, trace %v", rc, why, r.deletes.Load(), exists(p))
		}
	})
	t.Run("the entry carries another description: left in place", func(t *testing.T) {
		r := newRemoveIGD(t)
		r.description = "game console"
		p := writeTrace(t, t.TempDir())
		if rc, _ := upnpRemove(none, r.gateway(), p); rc != exitStopped || r.deletes.Load() != 0 || exists(p) {
			t.Fatalf("exit %d, %d deletes", rc, r.deletes.Load())
		}
	})
	t.Run("the gateway holds no such entry", func(t *testing.T) {
		r := newRemoveIGD(t)
		r.entryFault = 714
		p := writeTrace(t, t.TempDir())
		if rc, _ := upnpRemove(none, r.gateway(), p); rc != exitStopped || r.deletes.Load() != 0 || exists(p) {
			t.Fatalf("exit %d, %d deletes, trace %v", rc, r.deletes.Load(), exists(p))
		}
	})
	t.Run("the delete fails: a real error, the trace stays", func(t *testing.T) {
		r := newRemoveIGD(t)
		r.deleteFault = 606
		p := writeTrace(t, t.TempDir())
		if rc, why := upnpRemove(none, r.gateway(), p); rc != exitFailed || !exists(p) || !strings.Contains(why, "606") {
			t.Fatalf("exit %d (%s), trace %v", rc, why, exists(p))
		}
	})
	t.Run("the entry cannot be read: a real error, nothing deleted", func(t *testing.T) {
		r := newRemoveIGD(t)
		r.entryFault = 501
		p := writeTrace(t, t.TempDir())
		if rc, _ := upnpRemove(none, r.gateway(), p); rc != exitFailed || r.deletes.Load() != 0 || !exists(p) {
			t.Fatalf("exit %d, %d deletes", rc, r.deletes.Load())
		}
	})
	t.Run("the trace names another gateway than the one that answers: nothing sent to it", func(t *testing.T) {
		r := newRemoveIGD(t)
		dir := t.TempDir()
		p := writeTrace(t, dir)
		b, _ := os.ReadFile(p)
		if err := os.WriteFile(p, []byte(strings.Replace(string(b), `"127.0.0.1"`, `"`+testaddr.Host("192.168.1.0/24", 1)+`"`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		if rc, _ := upnpRemove(none, r.gateway(), p); rc != exitStopped || r.requests.Load() != 0 || !exists(p) {
			t.Fatalf("exit %d, %d requests, trace %v", rc, r.requests.Load(), exists(p))
		}
	})
}

func TestUPnPRemoveHasNothingToDo(t *testing.T) {
	t.Run("no trace: no search", func(t *testing.T) {
		r := newRemoveIGD(t)
		if rc, why := upnpRemove(envOf(map[string]string{}), r.gateway(), filepath.Join(t.TempDir(), "forward.json")); rc != exitStopped || why == "" {
			t.Fatalf("exit %d (%s)", rc, why)
		}
		time.Sleep(100 * time.Millisecond)
		if r.searches.Load() != 0 || r.requests.Load() != 0 {
			t.Fatalf("%d searches, %d requests", r.searches.Load(), r.requests.Load())
		}
	})
	t.Run("Windows forwards the port: no request from Linux, the trace is not touched", func(t *testing.T) {
		r := newRemoveIGD(t)
		p := writeTrace(t, t.TempDir())
		for _, m := range []string{"nat", "mirrored"} {
			if rc, why := upnpRemove(envOf(map[string]string{"DENDRA_WINDOWS_PORT_FORWARD": m}), r.gateway(), p); rc != exitStopped || !strings.Contains(why, "Windows") {
				t.Fatalf("%s: exit %d (%s)", m, rc, why)
			}
		}
		time.Sleep(100 * time.Millisecond)
		if r.searches.Load() != 0 || r.requests.Load() != 0 || !exists(p) {
			t.Fatalf("%d searches, %d requests, trace %v", r.searches.Load(), r.requests.Load(), exists(p))
		}
	})
	t.Run("no gateway answers: 0, the trace stays", func(t *testing.T) {
		silent, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		g := newUPnPGateway()
		g.group, g.wait = silent.LocalAddr().String(), 300*time.Millisecond
		p := writeTrace(t, t.TempDir())
		if rc, why := upnpRemove(envOf(map[string]string{}), g, p); rc != exitStopped || !exists(p) || !strings.Contains(why, "no UPnP gateway") {
			t.Fatalf("exit %d (%s), trace %v", rc, why, exists(p))
		}
	})
	t.Run("a trace that does not read: a real error", func(t *testing.T) {
		r := newRemoveIGD(t)
		for _, body := range []string{"not json", `{"protocol":"UDP","external_port":26656,"internal_port":26656,"internal_client":"` + testaddr.Host("192.168.1.0/24", 23) + `","gateway":"127.0.0.1"}`,
			`{"protocol":"TCP","external_port":0,"internal_port":26656,"internal_client":"` + testaddr.Host("192.168.1.0/24", 23) + `","gateway":"127.0.0.1"}`,
			`{"protocol":"TCP","external_port":26656,"internal_port":26656,"internal_client":"nobody","gateway":"127.0.0.1"}`} {
			p := filepath.Join(t.TempDir(), "forward.json")
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if rc, _ := upnpRemove(envOf(map[string]string{}), r.gateway(), p); rc != exitFailed || r.requests.Load() != 0 {
				t.Fatalf("%s: exit %d, %d requests", body, rc, r.requests.Load())
			}
		}
	})
}

// The verb's remove form: --remove takes --trace and no --out.
func TestUPnPRemoveVerbArguments(t *testing.T) {
	r := newRemoveIGD(t)
	old := upnpGatewayFor
	upnpGatewayFor = r.gateway
	t.Cleanup(func() { upnpGatewayFor = old })
	t.Setenv("DENDRA_WINDOWS_PORT_FORWARD", "")
	p := writeTrace(t, t.TempDir())
	if rc := upnpCLI([]string{"--remove", "--trace", p}); rc != exitStopped || exists(p) || r.deletes.Load() != 1 {
		t.Fatalf("exit %d, trace %v, %d deletes", rc, exists(p), r.deletes.Load())
	}
	for _, args := range [][]string{{"--remove"}, {"--remove", "--trace", p, "--out", p}} {
		if rc := upnpCLI(args); rc != exitRefused {
			t.Fatalf("%v: exit %d", args, rc)
		}
	}
}

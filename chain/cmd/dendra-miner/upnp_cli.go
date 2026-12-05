package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"

	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func init() {
	verbs["upnp"] = upnpCLI
	verbsWithoutNetwork["upnp"] = true
}

// The states of the result the upnp verb writes for node-init (node_init.go::externalAddress).
const (
	upnpMapped = "mapped" // the gateway forwards the port, and its external address is public
	upnpOff    = "off"    // no request was made
	upnpFailed = "failed" // a request was made and did not give a public address
)

// upnpResult is the file the upnp verb writes, and node-init reads.
type upnpResult struct {
	CheckedAt       int64  `json:"checked_at,omitempty"`
	State           string `json:"state"`
	ExternalAddress string `json:"external_address,omitempty"`
	Why             string `json:"why,omitempty"`
}

const (
	// ssdpWait is how long the search waits for answers: the `MX` of the request (2 s) and one second for the path.
	ssdpWait = 3 * time.Second
	// upnpHTTPTimeout bounds one request to the gateway, which sits on this machine's own network.
	upnpHTTPTimeout = 5 * time.Second
	// The bounds of the gateway's documents: its description, and one answer of its control point.
	upnpDescBound = 256 << 10
	upnpSOAPBound = 64 << 10
	// upnpDescription names the forward on the gateway's page.
	upnpDescription = "dendra node"
)

// ssdpGroup is the address every UPnP device listens on for a search (UPnP Device Architecture 1.1, 1.3.2): a
// multicast group, the same on every network.
var ssdpGroup = net.JoinHostPort(net.IPv4(239, 255, 255, 250).String(), "1900")

// upnpServices are the services of an Internet gateway device that forward a port, in the order they are tried.
var upnpServices = []string{
	"urn:schemas-upnp-org:service:WANIPConnection:2",
	"urn:schemas-upnp-org:service:WANIPConnection:1",
	"urn:schemas-upnp-org:service:WANPPPConnection:1",
}

// upnpSearchTargets are the devices a search asks for: an Internet gateway device of either version.
var upnpSearchTargets = []string{
	"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
	"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
}

// upnpGateway is the gateway as the verb reaches it; every function that leaves the process is a field, so that a
// bench replaces the network with httptest servers and a local UDP responder.
type upnpGateway struct {
	// group is where the search goes; ssdpGroup outside the benches. wait is how long it waits; zero is ssdpWait.
	group string
	wait  time.Duration
	// allow says whether an address may be a gateway's: a private or link-local address of this machine's network.
	// A gateway's description and control point are read at the address that answered the search, never elsewhere.
	allow func(net.IP) bool
	// localFor is the address of this machine on the path to the gateway: the internal client of the forward.
	localFor func(gw net.IP) (net.IP, error)
	client   *http.Client
	// posed is the forward this run asked for and the gateway accepted: what upnpRemove may take off later.
	posed *upnpTrace
}

// upnpTrace is the forward the kit posed, as the upnp verb keeps it (--trace): upnpRemove takes off this entry and
// no other, and only while the gateway still shows it to the same machine under the kit's description.
type upnpTrace struct {
	Protocol       string `json:"protocol"`
	ExternalPort   int    `json:"external_port"`
	InternalPort   int    `json:"internal_port"`
	InternalClient string `json:"internal_client"`
	Gateway        string `json:"gateway"`
	Description    string `json:"description"`
}

// upnpGatewayFor is the gateway the verb reaches; a bench points it at a fake.
var upnpGatewayFor = newUPnPGateway

func newUPnPGateway() *upnpGateway {
	return &upnpGateway{
		group: ssdpGroup,
		allow: func(ip net.IP) bool { return ip.To4() != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) },
		localFor: func(gw net.IP) (net.IP, error) {
			c, err := net.Dial("udp4", net.JoinHostPort(gw.String(), "1900"))
			if err != nil {
				return nil, err
			}
			defer c.Close()
			a, ok := c.LocalAddr().(*net.UDPAddr)
			if !ok || a.IP.To4() == nil {
				return nil, errors.New("no IPv4 address on the path to the gateway")
			}
			return a.IP.To4(), nil
		},
		// The gateway is on this machine's own network and carries no secret: plain HTTP, as UPnP has it, held to the
		// address that answered the search (gatewayURL), never through a proxy, never following a redirect.
		client: &http.Client{
			Timeout:       upnpHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: upnpHTTPTimeout}).DialContext,
				DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10},
		},
	}
}

// ssdpReply is one answer to the search: the address it came from, and the description it names.
type ssdpReply struct {
	from     net.IP
	location string
}

// discover sends the search to g.group and collects the answers for wait.
func (g *upnpGateway) discover(wait time.Duration) ([]ssdpReply, error) {
	target, err := net.ResolveUDPAddr("udp4", g.group)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	for _, st := range upnpSearchTargets {
		msg := "M-SEARCH * HTTP/1.1\r\nHOST: " + ssdpGroup + "\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + st + "\r\n\r\n"
		if _, err := conn.WriteToUDP([]byte(msg), target); err != nil {
			return nil, err
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	var out []ssdpReply
	seen := map[string]bool{}
	buf := make([]byte, 4096)
	for {
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		r, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buf[:n])), nil)
		if err != nil || r.StatusCode != 200 {
			continue
		}
		loc := strings.TrimSpace(r.Header.Get("Location"))
		_ = r.Body.Close()
		if loc == "" || seen[from.IP.String()+" "+loc] {
			continue
		}
		seen[from.IP.String()+" "+loc] = true
		out = append(out, ssdpReply{from: from.IP, location: loc})
	}
	return out, nil
}

// gatewayURL is raw resolved against base, held to http at the gateway's own address gw: a description that sends
// the control point elsewhere is not followed.
func gatewayURL(base *url.URL, raw string, gw net.IP) (*url.URL, error) {
	u, err := base.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" || u.User != nil || !net.ParseIP(u.Hostname()).Equal(gw) {
		return nil, fmt.Errorf("%s is not an http address of the gateway %s", u.Redacted(), gw)
	}
	return u, nil
}

// read sends r and reads at most limit bytes of its answer.
func (g *upnpGateway) read(r *http.Request, limit int64) ([]byte, int, error) {
	resp, err := g.client.Do(r)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(b)) > limit {
		return nil, resp.StatusCode, fmt.Errorf("an answer of more than %d bytes", limit)
	}
	return b, resp.StatusCode, nil
}

type upnpDevice struct {
	Services []struct {
		Type    string `xml:"serviceType"`
		Control string `xml:"controlURL"`
	} `xml:"serviceList>service"`
	Devices []upnpDevice `xml:"deviceList>device"`
}

// control finds, in the description at location, the control point of a service that forwards a port.
func (g *upnpGateway) control(location string, gw net.IP) (*url.URL, string, error) {
	loc, err := url.Parse(location)
	if err != nil {
		return nil, "", err
	}
	if loc, err = gatewayURL(loc, location, gw); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequest("GET", loc.String(), nil)
	if err != nil {
		return nil, "", err
	}
	b, code, err := g.read(req, upnpDescBound)
	if err != nil {
		return nil, "", err
	}
	if code != 200 {
		return nil, "", fmt.Errorf("its description answered HTTP %d", code)
	}
	var root struct {
		URLBase string     `xml:"URLBase"`
		Device  upnpDevice `xml:"device"`
	}
	if err := xml.Unmarshal(b, &root); err != nil {
		return nil, "", fmt.Errorf("its description is not a UPnP device description")
	}
	base := loc
	if strings.TrimSpace(root.URLBase) != "" {
		if base, err = gatewayURL(loc, root.URLBase, gw); err != nil {
			return nil, "", err
		}
	}
	found := map[string]string{}
	var walk func(d upnpDevice, depth int)
	walk = func(d upnpDevice, depth int) {
		if depth > 8 {
			return
		}
		for _, s := range d.Services {
			if _, ok := found[strings.TrimSpace(s.Type)]; !ok {
				found[strings.TrimSpace(s.Type)] = s.Control
			}
		}
		for _, c := range d.Devices {
			walk(c, depth+1)
		}
	}
	walk(root.Device, 0)
	for _, st := range upnpServices {
		if c, ok := found[st]; ok {
			u, err := gatewayURL(base, c, gw)
			if err != nil {
				return nil, "", err
			}
			return u, st, nil
		}
	}
	return nil, "", errors.New("it offers no WANIPConnection or WANPPPConnection service")
}

// soapError is a UPnP error answer: its code and description.
type soapError struct {
	code int
	text string
}

func (e *soapError) Error() string {
	switch e.code {
	case 718:
		return "the gateway already forwards this port to another machine (UPnP error 718)"
	case 606:
		return "the gateway does not allow this request (UPnP error 606): its UPnP may be read-only"
	}
	return fmt.Sprintf("the gateway refused the request (UPnP error %d %s)", e.code, e.text)
}

// soap calls action on the control point with args, in order, and answers the text of the elements of the answer.
func (g *upnpGateway) soap(ctl *url.URL, service, action string, args [][2]string) (map[string]string, error) {
	var body strings.Builder
	body.WriteString(`<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	body.WriteString(`<u:` + action + ` xmlns:u="` + service + `">`)
	for _, a := range args {
		body.WriteString("<" + a[0] + ">")
		_ = xml.EscapeText(&body, []byte(a[1]))
		body.WriteString("</" + a[0] + ">")
	}
	body.WriteString(`</u:` + action + `></s:Body></s:Envelope>`)
	req, err := http.NewRequest("POST", ctl.String(), strings.NewReader(body.String()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+service+"#"+action+`"`)
	b, code, err := g.read(req, upnpSOAPBound)
	if err != nil {
		return nil, err
	}
	fields := soapFields(b)
	if code != 200 {
		if c, err := strconv.Atoi(fields["errorCode"]); err == nil {
			return nil, &soapError{code: c, text: fields["errorDescription"]}
		}
		return nil, fmt.Errorf("the gateway answered %s with HTTP %d", action, code)
	}
	return fields, nil
}

// soapFields is the text of every element of a `SOAP` answer, by its local name (the first of each name).
func soapFields(b []byte) map[string]string {
	out := map[string]string{}
	d := xml.NewDecoder(bytes.NewReader(b))
	name := ""
	for {
		t, err := d.Token()
		if err != nil {
			return out
		}
		switch e := t.(type) {
		case xml.StartElement:
			name = e.Name.Local
		case xml.CharData:
			if _, seen := out[name]; name != "" && !seen && strings.TrimSpace(string(e)) != "" {
				out[name] = strings.TrimSpace(string(e))
			}
		case xml.EndElement:
			name = ""
		}
	}
}

// forward asks the first gateway that answers to forward TCP port to this machine, and reads its external address.
func (g *upnpGateway) forward(port, internal int) (string, error) {
	wait := g.wait
	if wait <= 0 {
		wait = ssdpWait
	}
	replies, err := g.discover(wait)
	if err != nil {
		return "", fmt.Errorf("the search for a gateway could not be sent: %v", err)
	}
	if len(replies) == 0 {
		return "", errors.New("no UPnP gateway answered on this network (UPnP may be off on the router)")
	}
	why := ""
	for _, r := range replies {
		if !g.allow(r.from) {
			why = firstOf(why, fmt.Sprintf("an answer came from %s, which is not an address of this network", r.from))
			continue
		}
		ctl, service, err := g.control(r.location, r.from)
		if err != nil {
			why = firstOf(why, fmt.Sprintf("the gateway %s: %v", r.from, err))
			continue
		}
		local, err := g.localFor(r.from)
		if err != nil {
			return "", fmt.Errorf("this machine's address towards the gateway %s: %v", r.from, err)
		}
		p := strconv.Itoa(port)
		entry, readErr := g.soap(ctl, service, "GetSpecificPortMappingEntry", [][2]string{{"NewRemoteHost", ""}, {"NewExternalPort", p}, {"NewProtocol", "TCP"}})
		var fault *soapError
		if readErr != nil && !(errors.As(readErr, &fault) && fault.code == 714) {
			return "", fmt.Errorf("could not check ownership of TCP %d: %w", port, readErr)
		}
		if readErr == nil && (entry["NewInternalClient"] != local.String() || entry["NewInternalPort"] != strconv.Itoa(internal) || entry["NewPortMappingDescription"] != upnpDescription) {
			return "", fmt.Errorf("TCP %d already belongs to another mapping", port)
		}

		if _, err := g.soap(ctl, service, "AddPortMapping", [][2]string{{"NewRemoteHost", ""}, {"NewExternalPort", p},
			{"NewProtocol", "TCP"}, {"NewInternalPort", strconv.Itoa(internal)}, {"NewInternalClient", local.String()}, {"NewEnabled", "1"},
			{"NewPortMappingDescription", upnpDescription}, {"NewLeaseDuration", "300"}}); err != nil {
			return "", fmt.Errorf("the gateway %s did not forward TCP %d to %s: %v", r.from, port, local, err)
		}
		g.posed = &upnpTrace{Protocol: "TCP", ExternalPort: port, InternalPort: internal, InternalClient: local.String(),
			Gateway: r.from.String(), Description: upnpDescription}
		f, err := g.soap(ctl, service, "GetExternalIPAddress", nil)
		if err != nil {
			return "", fmt.Errorf("the gateway %s forwards TCP %d, and did not give its external address: %v", r.from, port, err)
		}
		ext := net.ParseIP(f["NewExternalIPAddress"])
		if ext == nil || ext.To4() == nil {
			return "", fmt.Errorf("the gateway %s forwards TCP %d, and its external address %q is not an IPv4 address", r.from, port, f["NewExternalIPAddress"])
		}
		if !publicIPv4(ext.To4()) {
			return "", fmt.Errorf("the gateway %s forwards TCP %d, but its external address %s is not public (a second router, or the provider's carrier NAT, stands in front of it): peers cannot dial it", r.from, port, ext)
		}
		return net.JoinHostPort(ext.To4().String(), p), nil
	}
	return "", errors.New(why)
}

// upnpDecide is the verb's decision, said once: no request at all when Windows forwards the port (WSL), or when
// DENDRA_UPNP is not on; otherwise the forward, whose failure is a result, never a stop of the node.
func upnpDecide(getenv func(string) string, g *upnpGateway, port int) upnpResult {
	if f := getenv("DENDRA_WINDOWS_PORT_FORWARD"); f != "" {
		return upnpResult{State: upnpOff, Why: fmt.Sprintf("Windows forwards port %d to this system (DENDRA_WINDOWS_PORT_FORWARD=%s): no UPnP request is made from Linux", port, f)}
	}
	switch v := getenv("DENDRA_UPNP"); v {
	case "on":
	case "off":
		return upnpResult{State: upnpOff, Why: fmt.Sprintf("DENDRA_UPNP=off: no UPnP request is made, and port %d is not opened on the gateway", port)}
	case "":
		return upnpResult{State: upnpOff, Why: "DENDRA_UPNP is not set: no UPnP request is made"}
	default:
		return upnpResult{State: upnpOff, Why: fmt.Sprintf("DENDRA_UPNP=%q is neither on nor off: no UPnP request is made", v)}
	}
	if port < 1024 || port > 65535 {
		return upnpResult{State: upnpFailed, Why: "invalid WAN port"}
	}
	internal := port
	if raw := getenv("DENDRA_P2P_PORT"); raw != "" {
		var err error
		internal, err = strconv.Atoi(raw)
		if err != nil || internal < 1024 || internal > 65535 {
			return upnpResult{State: upnpFailed, Why: "invalid host port"}
		}
	}
	addr, err := g.forward(port, internal)
	if err != nil {
		return upnpResult{State: upnpFailed, Why: err.Error() + "; the node runs with outgoing connections. Check manual forwarding and the witness result"}
	}
	return upnpResult{State: upnpMapped, ExternalAddress: addr, Why: fmt.Sprintf("the gateway forwards TCP %d to this machine; candidate %s", port, addr)}
}

// readUPnPResult reads the file the verb wrote: false when it is absent or does not read.
func readUPnPResult(path string) (upnpResult, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return upnpResult{}, false
	}
	var r upnpResult
	if json.Unmarshal(b, &r) != nil {
		return upnpResult{}, false
	}
	return r, true
}

// upnpCLI is the one-shot upnp service of the mainnet kit's node (deploy/mainnet-miner/docker-compose.node.yml): it
// runs on the host network, where the gateway answers a search, writes its result for node-init (--out), and
// always ends with 0: a gateway that does not forward the port leaves a node that dials out, never a stopped one.
//
// With --trace it also keeps the forward it posed (upnpTrace), for upnp --remove (deploy/mainnet-miner/upnp.sh remove,
// at the uninstallation). A run that poses nothing leaves an older trace alone: that forward is still on the gateway.
func upnpCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner upnp", flag.ContinueOnError)
	out := flags.String("out", "", "the result file node-init reads")
	trace := flags.String("trace", "", "the file that keeps the forward this kit posed")
	watch := flags.Bool("watch", false, "check the address and mapping every minute")
	remove := flags.Bool("remove", false, "take off the forward --trace names, and nothing else")
	port := flags.Int("port", nodeP2PPort, "the TCP port to forward")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *port < 1024 || *port > 65535 ||
		(*remove && (*trace == "" || *out != "")) || (!*remove && *out == "") {
		fmt.Fprintln(os.Stderr, "upnp takes --out <file>, and optionally --trace <file> and --port; or --remove --trace <file>")
		return exitRefused
	}
	if host := os.Getenv("DENDRA_P2P_PORT"); !*remove && host != "" {
		n, err := strconv.Atoi(host)
		if err != nil || n < 1024 || n > 65535 {
			fmt.Fprintln(os.Stderr, "invalid host port")
			return exitRefused
		}
	}
	g := upnpGatewayFor()
	if *remove {
		rc, why := upnpRemove(os.Getenv, g, *trace)
		fmt.Println("[upnp] " + why)
		return rc
	}
	for {
		writeUPnPResult(g, *port, *out, *trace)
		if !*watch {
			break
		}
		time.Sleep(time.Minute)
		g = upnpGatewayFor()
	}

	return exitStopped
}

func writeUPnPResult(g *upnpGateway, port int, out, trace string) {
	r := hostCandidate(os.Getenv, g, port, trace)
	r.CheckedAt = time.Now().Unix()
	fmt.Println("[upnp] " + r.Why)
	b, _ := json.MarshalIndent(r, "", "  ")
	if err := wire.PrivateWrite(out, append(b, '\n')); err != nil {
		// An older result must not outlive this run: node-init would give its peers the address it names.
		_ = os.Remove(out)
		fmt.Println("[upnp] the result could not be written (" + err.Error() + "): node-init gives its peers no address from it")
	}
	if trace != "" && g.posed != nil {
		t, _ := json.MarshalIndent(g.posed, "", "  ")
		if err := wire.PrivateWrite(trace, append(t, '\n')); err != nil {
			fmt.Println("[upnp] the forward could not be kept in " + trace + " (" + err.Error() + "): an uninstallation will not take it off; remove it on the router's page")
		}
	}
}

var hostInterfaceAddrs = net.InterfaceAddrs

// hostCandidate runs in the host network namespace.
func hostCandidate(getenv func(string) string, g *upnpGateway, port int, trace string) upnpResult {
	if getenv("DENDRA_WINDOWS_PORT_FORWARD") != "" && trace != "" {
		const file = "/data/windows/address"
		fi, err := os.Stat(file)
		if err != nil || time.Since(fi.ModTime()) > 3*time.Minute {
			return upnpResult{State: upnpOff, Why: "Windows has not supplied a recent address"}
		}
		b, err := os.ReadFile(file)
		if addr := strings.TrimSpace(string(b)); err == nil && publicP2PAddress(addr) == "" {
			return upnpResult{State: "direct", ExternalAddress: addr, Why: "Windows supplied the WAN address"}
		}
	}
	result := upnpDecide(getenv, g, port)
	if result.State == upnpMapped || getenv("DENDRA_WINDOWS_PORT_FORWARD") != "" || getenv("DENDRA_DISCOVER_ADDRESS") != "on" {
		return result
	}
	ifaces, _ := hostInterfaceAddrs()
	hostPort := getenv("DENDRA_P2P_PORT")
	if hostPort == "" {
		hostPort = strconv.Itoa(port)
	}
	for _, iface := range ifaces {
		ip, _, err := net.ParseCIDR(iface.String())
		if err != nil || ip.To4() == nil {
			continue
		}
		addr := net.JoinHostPort(ip.String(), hostPort)
		if publicP2PAddress(addr) == "" {
			return upnpResult{State: "direct", ExternalAddress: addr, Why: "public IPv4 candidate on the host interface"}
		}
	}
	return result
}

// readUPnPTrace reads the forward the kit kept: nil and no error when there is none; an error when the file is there
// and does not read as a TCP forward of one port to one IPv4 address of a gateway.
func readUPnPTrace(path string) (*upnpTrace, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t upnpTrace
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s does not read: %v", path, err)
	}
	ip, gw := net.ParseIP(t.InternalClient), net.ParseIP(t.Gateway)
	if t.Protocol != "TCP" || t.ExternalPort < 1 || t.ExternalPort > 65535 || t.InternalPort < 1 || t.InternalPort > 65535 ||
		ip == nil || ip.To4() == nil || gw == nil || gw.To4() == nil {
		return nil, fmt.Errorf("%s is not a TCP forward of one port to an IPv4 address (%+v)", path, t)
	}
	return &t, nil
}

// upnpRemove takes off the forward the trace names: exitStopped when nothing of the kit's is left to take off (it is
// gone, or the gateway holds no such entry, or the entry is no longer the kit's, or no trace was kept, or no gateway
// answers, or Windows forwards the port), exitFailed on a real error (the trace does not read, the gateway answers
// and cannot read or delete the entry). The trace is removed once the gateway holds nothing of the kit's; it stays
// when no gateway answers, so that a later run on the same network takes the forward off.
func upnpRemove(getenv func(string) string, g *upnpGateway, path string) (int, string) {
	if f := getenv("DENDRA_WINDOWS_PORT_FORWARD"); f != "" {
		return exitStopped, fmt.Sprintf("Windows forwards the port to this system (DENDRA_WINDOWS_PORT_FORWARD=%s): no UPnP request is made from Linux", f)
	}
	t, err := readUPnPTrace(path)
	if err != nil {
		return exitFailed, "the kept forward cannot be read, nothing was sent: " + err.Error()
	}
	if t == nil {
		return exitStopped, "this kit kept no forward (" + path + "): nothing to take off"
	}
	drop := func(why string) (int, string) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return exitFailed, why + "; the kept forward could not be removed: " + err.Error()
		}
		return exitStopped, why
	}
	wait := g.wait
	if wait <= 0 {
		wait = ssdpWait
	}
	replies, err := g.discover(wait)
	if err != nil {
		return exitStopped, fmt.Sprintf("no UPnP gateway could be searched for (%v): the forward of TCP %d to %s on %s stays kept in %s; remove it on the router's page if it is there", err, t.ExternalPort, t.InternalClient, t.Gateway, path)
	}
	gw := net.ParseIP(t.Gateway)
	for _, r := range replies {
		if !g.allow(r.from) || !r.from.Equal(gw) {
			continue
		}
		ctl, service, err := g.control(r.location, r.from)
		if err != nil {
			return exitFailed, fmt.Sprintf("the gateway %s answers, and its control point cannot be read: %v; the forward stays kept in %s", gw, err, path)
		}
		p := strconv.Itoa(t.ExternalPort)
		key := [][2]string{{"NewRemoteHost", ""}, {"NewExternalPort", p}, {"NewProtocol", "TCP"}}
		e, err := g.soap(ctl, service, "GetSpecificPortMappingEntry", key)
		var se *soapError
		if errors.As(err, &se) && se.code == 714 {
			return drop(fmt.Sprintf("the gateway %s holds no forward of TCP %d any more: nothing to take off", gw, t.ExternalPort))
		}
		if err != nil {
			return exitFailed, fmt.Sprintf("the gateway %s did not say what it forwards on TCP %d: %v; nothing was deleted, the forward stays kept in %s", gw, t.ExternalPort, err, path)
		}
		if e["NewInternalClient"] != t.InternalClient || e["NewInternalPort"] != strconv.Itoa(t.InternalPort) || e["NewPortMappingDescription"] != t.Description {
			return drop(fmt.Sprintf("the gateway %s forwards TCP %d to %s:%s (%q), not the kit's forward to %s:%d: left in place", gw, t.ExternalPort,
				e["NewInternalClient"], e["NewInternalPort"], e["NewPortMappingDescription"], t.InternalClient, t.InternalPort))
		}
		if _, err := g.soap(ctl, service, "DeletePortMapping", key); err != nil {
			if errors.As(err, &se) && se.code == 714 {
				return drop(fmt.Sprintf("the gateway %s holds no forward of TCP %d any more: nothing to take off", gw, t.ExternalPort))
			}
			return exitFailed, fmt.Sprintf("the gateway %s did not take off the forward of TCP %d to %s: %v; it stays kept in %s", gw, t.ExternalPort, t.InternalClient, err, path)
		}
		return drop(fmt.Sprintf("the gateway %s no longer forwards TCP %d to %s: taken off", gw, t.ExternalPort, t.InternalClient))
	}
	return exitStopped, fmt.Sprintf("no UPnP gateway answered as %s on this network: the forward of TCP %d to %s stays kept in %s; remove it on the router's page if it is there", gw, t.ExternalPort, t.InternalClient, path)
}

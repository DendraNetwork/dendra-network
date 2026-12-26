// Command dendra-rpc-gate stands between the public and the RPC of a Dendra access node. It answers the methods the
// network's own clients call and refuses every other one, closed by default: a method missing from its list is
// refused, a method CometBFT adds later stays closed until it is listed.
//
// Why: CometBFT's net_info and dump_consensus_state name every peer of the node, private ones included. On the access
// node, one of them is the validator; served in public, its identifier and address would be handed to anyone.
//
// It runs in the access node's network namespace (dendra_host.sh, compose/rpc-gate.yml): the node's RPC listens on
// 127.0.0.1 only, the gate listens on the port the host publishes, and nothing else reaches the node's RPC.
//
// Usage:
//
//	dendra-rpc-gate [-listen :26757] [-upstream http://127.0.0.1:26657] [-max-conns 400] [-exit-after 60s]
//	                [-rest-listen :1318] [-rest-upstream http://127.0.0.1:1317]
//
// -rest-listen: a second port for the node's REST (rest.go), with the same bound on transaction searches (bounded_search.go).
// Empty, the default, opens none. -rest-upstream is read in both cases: it tells the gate what a search would cost.
//
// -exit-after: when the node has not answered for that long, the gate exits, and Docker starts it again in the
// node's current namespace (a restarted node gets a new one, and a gate left in the old one would answer nothing).
// 0 never exits.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

func main() {
	listen := flag.String("listen", ":26757", "address the public reaches")
	upstream := flag.String("upstream", "http://127.0.0.1:26657", "the node's RPC, on its loopback")
	maxConns := flag.Int("max-conns", 400, "connections held at once; more wait")
	exitAfter := flag.Duration("exit-after", 60*time.Second, "exit when the node has not answered for this long (0: never)")
	restListen := flag.String("rest-listen", "", "address where the public reaches the REST (empty: none)")
	restUpstream := flag.String("rest-upstream", nodeREST, "the node's REST, on its loopback")
	proofSocket := flag.String("proof-socket", "", "Unix socket for private proof reads")
	flag.Parse()

	g := newGate(*upstream)
	g.rest = strings.TrimRight(*restUpstream, "/")
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("listen %s: %v", *listen, err)
	}
	if *exitAfter > 0 {
		go watch(g, *exitAfter, func() { os.Exit(1) })
	}
	if *restListen != "" {
		rest, err := net.Listen("tcp", *restListen)
		if err != nil {
			log.Fatalf("listen %s: %v", *restListen, err)
		}
		go func() { log.Fatal(publicServer(http.HandlerFunc(g.serveREST)).Serve(limitListener(rest, *maxConns))) }()
		log.Printf("dendra-rpc-gate: REST %s -> %s", *restListen, g.rest)
	}
	srv := publicServer(g)
	if *proofSocket != "" {
		proof, err := listenProof(*proofSocket)
		if err != nil {
			log.Fatalf("listen on proof socket: %v", err)
		}
		private := &http.Server{
			Handler: http.HandlerFunc(g.proofRPC), ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout: 10 * time.Second, WriteTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10,
		}
		go func() { log.Fatal(private.Serve(limitListener(proof, 4))) }()
	}
	log.Printf("dendra-rpc-gate: %s -> %s, %d methods allowed", *listen, g.upstream, len(allowed))
	log.Fatal(srv.Serve(limitListener(ln, *maxConns)))
}

func publicServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
}

func listenProof(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0660); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// watch asks the node's /health every few seconds and calls quit once it has gone unanswered for `after`. It has a
// client of its own: a public that holds every connection to the node never delays the probe.
func watch(g *gate, after time.Duration, quit func()) {
	every := after / 6
	if every < time.Second {
		every = time.Second
	}
	probe := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: every}
	last := time.Now()
	for {
		resp, err := probe.Get(g.upstream + "/health")
		if err == nil {
			ok := resp.StatusCode == http.StatusOK
			resp.Body.Close()
			if ok {
				last = time.Now()
			}
		}
		if time.Since(last) > after {
			log.Printf("dendra-rpc-gate: the node has not answered for %s, exiting to rejoin it", after)
			quit()
			return
		}
		time.Sleep(every)
	}
}

// limitListener holds at most n connections open at once; Accept waits for a free place.
func limitListener(l net.Listener, n int) net.Listener {
	return &limited{Listener: l, sem: make(chan struct{}, n)}
}

type limited struct {
	net.Listener
	sem chan struct{}
}

func (l *limited) Accept() (net.Conn, error) {
	l.sem <- struct{}{}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &release{Conn: c, free: func() { <-l.sem }}, nil
}

type release struct {
	net.Conn
	once sync.Once
	free func()
}

func (c *release) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.free)
	return err
}

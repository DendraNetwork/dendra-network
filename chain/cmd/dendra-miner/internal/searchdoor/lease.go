package searchdoor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	leaseTime  = 15 * time.Second
	leaseConns = 2
	leasesADay = 40 // for one engine, in 24 hours: a second wall if the searcher's own count is at fault
)

// desk opens one engine to the search tool for the time of one search. The searcher alone holds its socket:
//
//	searcher: LET www.bing.com
//	door:     OK, or NO when the name is not on the list, a lease is open, or this name had its 40 of the day
//	searcher: closes its writing side when the search is done
//	door:     its last line, with what passed: up=3012 down=48211 connections=1 cut=no
//
// The tool keeps its connections open between two searches, so only the end of a lease closes the engine.
type desk struct {
	names []string
	time  time.Duration
	now   func() time.Time

	mu      sync.Mutex
	current *lease
	granted map[string][]time.Time
}

type lease struct {
	host  string
	ctx   context.Context // done when the lease ends: every connection of the lease closes with it
	stop  context.CancelFunc
	conns int
	open  sync.WaitGroup

	mu       sync.Mutex
	up, down int64
	cut      bool
}

func newDesk(names []string) *desk {
	return &desk{names: names, time: leaseTime, now: time.Now, granted: map[string][]time.Time{}}
}

func (d *desk) listed(host string) bool { return slices.Contains(d.names, host) }

func (d *desk) let(host string) *lease {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current != nil || !d.listed(host) {
		return nil
	}
	now := d.now()
	last := slices.DeleteFunc(d.granted[host], func(t time.Time) bool { return now.Sub(t) >= 24*time.Hour })
	d.granted[host] = last
	if len(last) >= leasesADay {
		return nil
	}
	d.granted[host] = append(last, now)
	ctx, stop := context.WithTimeout(context.Background(), d.time)
	d.current = &lease{host: host, ctx: ctx, stop: stop}
	return d.current
}

// join adds a connection to the open lease, or returns nil. Whoever joined calls leave.
func (d *desk) join(host string) *lease {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := d.current
	if l == nil || l.host != host || l.conns == leaseConns || l.ctx.Err() != nil {
		return nil
	}
	l.conns++
	l.open.Add(1)
	return l
}

func (l *lease) leave(up, down int64, cut bool) {
	l.mu.Lock()
	l.up, l.down, l.cut = l.up+up, l.down+down, l.cut || cut
	l.mu.Unlock()
	l.open.Done()
}

// end closes the lease, waits until both sides of its connections are closed, and says what passed.
func (d *desk) end(l *lease) string {
	d.mu.Lock()
	d.current = nil
	d.mu.Unlock()
	l.stop()
	l.open.Wait()
	cut := "no"
	if l.cut {
		cut = "yes"
	}
	return fmt.Sprintf("END up=%d down=%d connections=%d cut=%s\n", l.up, l.down, l.conns, cut)
}

func (d *desk) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReaderSize(c, 512).ReadSlice('\n')
	var l *lease
	if host, ok := strings.CutPrefix(strings.TrimSuffix(string(line), "\n"), "LET "); ok && err == nil {
		l = d.let(host)
	}
	if l == nil {
		_, _ = io.WriteString(c, "NO\n")
		return
	}
	_ = c.SetDeadline(time.Now().Add(d.time))
	if _, err := io.WriteString(c, "OK\n"); err == nil {
		// The end comes when the searcher closes, when it is gone, or when the time is up: a read ends in the three cases.
		_, _ = c.Read(make([]byte, 1))
	}
	said := d.end(l)
	_ = c.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(c, said)
}

// ErrNotLet is the door's NO: a name that is not on its list, a lease that is still open, or a name that had its 40 of the day.
var ErrNotLet = errors.New("the search door did not open this engine")

// Lease is the searcher's side of an open lease.
type Lease struct {
	c    net.Conn
	read *bufio.Reader
}

// Passed is what went through the connections of a lease. Cut says that one of them reached its limit of bytes.
type Passed struct {
	Up, Down    int64
	Connections int
	Cut         bool
}

// Let asks the door to open one engine to the search tool. The caller ends the lease when the search is over; the door ends it
// by itself after 15 s, or when the caller is gone.
func Let(ctx context.Context, socket, host string) (*Lease, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	l := &Lease{c: c, read: bufio.NewReader(c)}
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = io.WriteString(c, "LET "+host+"\n")
	var said string
	if err == nil {
		said, err = l.read.ReadString('\n')
	}
	switch {
	case err != nil:
		c.Close()
		return nil, err
	case said != "OK\n":
		c.Close()
		return nil, ErrNotLet
	}
	_ = c.SetDeadline(time.Time{})
	return l, nil
}

// End closes the engine and says what passed. When it returns, no connection of the lease is open, unless it gives an error.
func (l *Lease) End() (Passed, error) {
	defer l.c.Close()
	_ = l.c.SetDeadline(time.Now().Add(2 * time.Second))
	if c, ok := l.c.(*net.UnixConn); ok {
		_ = c.CloseWrite() // it fails when the time was up and the door closed first: its last line is still there to read
	}
	said, err := l.read.ReadString('\n')
	if err != nil {
		return Passed{}, err
	}
	var p Passed
	var cut string
	if _, err := fmt.Sscanf(said, "END up=%d down=%d connections=%d cut=%s\n", &p.Up, &p.Down, &p.Connections, &cut); err != nil {
		return Passed{}, fmt.Errorf("the search door ended a lease with a line this program does not know: %w", err)
	}
	p.Cut = cut == "yes"
	return p, nil
}

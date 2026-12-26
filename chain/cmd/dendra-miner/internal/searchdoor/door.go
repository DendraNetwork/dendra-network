package searchdoor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"
)

const (
	waiting     = 16 // connections of one socket, waiting or open
	connectTime = 5 * time.Second
	passTime    = 15 * time.Second

	openUp   = 64 << 10
	engineUp = 8 << 10 // the greeting included. A search sends about 3 KB: 64 KB would let thousands of small ones through
	downMax  = 4 << 20
)

// Paths are the sockets of the door, each in a folder of its own that one program mounts.
type Paths struct {
	Open    string // the searcher asks the open sources here
	Lease   string // the searcher opens one engine here
	Engines string // the search tool reaches that engine here
}

// Door holds what every connection shares.
type Door struct {
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	dial   func(ctx context.Context, to netip.AddrPort) (net.Conn, error)
	near   func() ([]netip.Prefix, error)
	desk   *desk
	notes  notes
}

// caller is what one socket allows.
type caller struct {
	listed func(host string) bool
	hidden bool  // the greetings may carry an encrypted name: all those of the search tool do
	up     int64 // bytes sent upward by one connection
	desk   *desk // nil: the names of the list are always open
}

func newDoor(say io.Writer) *Door {
	return &Door{lookup: lookup, dial: dial, near: near, desk: newDesk(engineNames), notes: notes{say: say, last: map[string]time.Time{}}}
}

func (d *Door) sources() caller { return caller{listed: openName, up: openUp} }
func (d *Door) engines() caller {
	return caller{listed: d.desk.listed, hidden: true, up: engineUp, desk: d.desk}
}

// Run serves the three sockets until one of them fails or ctx is done.
func Run(ctx context.Context, p Paths, say io.Writer) error {
	return newDoor(say).run(ctx, p)
}

func (d *Door) run(ctx context.Context, p Paths) error {
	failed := make(chan error, 3)
	for path, handle := range map[string]func(net.Conn){
		p.Open:    func(c net.Conn) { d.pass(c, d.sources()) },
		p.Engines: func(c net.Conn) { d.pass(c, d.engines()) },
		p.Lease:   d.desk.serve,
	} {
		l, err := Listen(path)
		if err != nil {
			return err
		}
		defer l.Close()
		go func() { failed <- Serve(l, waiting, handle) }()
	}
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		return nil
	}
}

// Listen opens a socket that every user of the machine's search may connect to: which programs see it is decided by who
// mounts its folder. It removes the socket an earlier run left there, and nothing else.
func Listen(path string) (net.Listener, error) {
	switch info, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case info.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s exists and is not a socket: remove it, then start this program again", path)
	default:
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o666); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Serve hands each connection to handle, most at a time. One more is closed at once.
func Serve(l net.Listener, most int, handle func(net.Conn)) error {
	slots := make(chan struct{}, most)
	for {
		c, err := l.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				handle(c)
			}()
		default:
			c.Close()
		}
	}
}

// pass serves one connection of a caller, from the name it asks for to the last byte.
func (d *Door) pass(c net.Conn, from caller) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(greetingTime))
	host, refusal, err := readRequest(c)
	if err != nil {
		d.notes.add("a connection that does not speak SOCKS5")
		return
	}
	if refusal == socksOpen && !from.listed(host) {
		refusal = socksNotAllowed
	}
	if refusal != socksOpen {
		d.notes.add("a raw address, another port than 443, or a name that is not on the list")
		_ = reply(c, refusal)
		return
	}
	ctx := context.Background()
	var l *lease
	if from.desk != nil {
		if l = from.desk.join(host); l == nil {
			d.notes.add("an engine that is not open, or a third connection to it")
			_ = reply(c, socksNotAllowed)
			return
		}
		ctx = l.ctx
	}
	up, down, cut := d.carry(ctx, c, host, from)
	if l != nil {
		l.leave(up, down, cut)
	}
}

// carry connects the caller to the site and passes the bytes. Both sides are closed when it returns, and as soon as ctx
// is done.
func (d *Door) carry(ctx context.Context, c net.Conn, host string, from caller) (up, down int64, cut bool) {
	defer c.Close()
	ctx, stop := context.WithTimeout(ctx, passTime)
	defer stop()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	out, err := d.connect(ctx, host)
	if err != nil {
		d.notes.add(err.Error())
		code := byte(socksNoAnswer)
		if errors.Is(err, errNoAddress) {
			code = socksNotAllowed
		}
		_ = c.SetWriteDeadline(time.Now().Add(time.Second))
		_ = reply(c, code)
		return 0, 0, false
	}
	defer out.Close()
	defer context.AfterFunc(ctx, func() { out.Close() })()
	_ = c.SetWriteDeadline(time.Now().Add(greetingTime))
	if reply(c, socksOpen) != nil {
		return 0, 0, false
	}
	g, err := readGreeting(c, int(from.up))
	if err != nil || g.name != host || g.hidden && !from.hidden {
		d.notes.add("a greeting that names another site, names none, or hides a second name")
		return 0, 0, false
	}
	deadline := time.Now().Add(passTime)
	_, _ = c.SetDeadline(deadline), out.SetDeadline(deadline)
	if _, err := out.Write(g.bytes); err != nil {
		return 0, 0, false
	}
	return exchange(c, out, int64(len(g.bytes)), from.up)
}

// exchange passes bytes both ways until a side ends or reaches its limit, then closes the two. sent went upward already.
func exchange(c, out net.Conn, sent, upMax int64) (up, down int64, cut bool) {
	var both sync.WaitGroup
	both.Go(func() {
		up, cut = limited(out, c, sent, upMax)
		_, _ = c.Close(), out.Close()
	})
	down, _ = limited(c, out, 0, downMax)
	_, _ = c.Close(), out.Close()
	both.Wait()
	return up, down, cut
}

// limited copies until the source ends, and stops before the bytes that would pass max.
func limited(to io.Writer, from io.Reader, sent, max int64) (total int64, over bool) {
	buf := make([]byte, 16<<10)
	for {
		n, err := from.Read(buf)
		if sent+int64(n) > max {
			return sent, true
		}
		if n > 0 {
			if _, err := to.Write(buf[:n]); err != nil {
				return sent, false
			}
			sent += int64(n)
		}
		if err != nil {
			return sent, false
		}
	}
}

// notes prints why the door closed a connection, each reason once a minute at most. It never prints the name that was asked
// for: a page that took the search tool over could write a reader's words in one.
type notes struct {
	mu   sync.Mutex
	say  io.Writer
	last map[string]time.Time
}

func (n *notes) add(reason string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if now := time.Now(); now.Sub(n.last[reason]) >= time.Minute {
		n.last[reason] = now
		fmt.Fprintf(n.say, "%s search-door closed %s\n", now.UTC().Format(time.RFC3339), reason)
	}
}

package server

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
)

// places is a listener that has only so many connections at once. Of them, at most half haven't shown who they are yet: on
// the agents' port a certificate that the server takes, on the people port a token or a session. Of those, at most half are
// from one address. A connection that would be one too many doesn't wait behind them, and isn't refused: the oldest that
// hasn't shown who it is goes, of its address or of all, as that one has had the longest time to. So whoever only reaches a
// port takes no place for longer than it takes the next agent or person to come (decision 39). Only when every place is
// taken by one that has shown who it is does a new connection wait, as with netutil.LimitListener.
type places struct {
	net.Listener
	total int
	// closed is told of each connection that went to make room, and waits of each that waits for a place. Neither is
	// called with the lock held.
	closed func(from string)
	waits  func()

	mu     sync.Mutex
	room   *sync.Cond // a place was given back, or the listener closed
	all    int
	asking []*placed // those that haven't shown who they are, the oldest first
	done   bool
}

func newPlaces(l net.Listener, total int, closed func(from string), waits func()) *places {
	p := &places{Listener: l, total: total, closed: closed, waits: waits}
	p.room = sync.NewCond(&p.mu)
	return p
}

// placed is a connection that has one of the places.
type placed struct {
	net.Conn
	p    *places
	from string // its address, without the port
	gone bool   // its place was given back
}

// placeKey is where the people port's requests find their connection's place.
type placeKey struct{}

// Accept takes the next connection, and makes room for it if it has to.
func (p *places) Accept() (net.Conn, error) {
	conn, err := p.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c := &placed{Conn: conn, p: p, from: addressOf(conn.RemoteAddr())}
	p.mu.Lock()
	var out *placed
	same := 0
	for _, a := range p.asking {
		if a.from == c.from {
			same++
		}
	}
	switch {
	case same >= max(1, p.total/4):
		out = p.oldest(c.from)
	case len(p.asking) >= max(1, p.total/2), p.all >= p.total:
		out = p.oldest("")
	}
	if out != nil {
		p.forget(out)
	}
	waited := false
	for p.all >= p.total && !p.done { // each has shown who it is, so none goes
		if !waited {
			waited = true
			p.mu.Unlock()
			p.waits()
			p.mu.Lock()
		}
		p.room.Wait()
	}
	if p.done {
		p.mu.Unlock()
		conn.Close()
		return nil, net.ErrClosed
	}
	p.all++
	p.asking = append(p.asking, c)
	p.mu.Unlock()
	if out != nil {
		out.Conn.Close()
		p.closed(out.from)
	}
	return c, nil
}

// oldest is the oldest connection that hasn't shown who it is, from this address or from any. p.mu is held.
func (p *places) oldest(from string) *placed {
	for _, a := range p.asking {
		if from == "" || a.from == from {
			return a
		}
	}
	return nil
}

// forget gives a connection's place back, once. p.mu is held.
func (p *places) forget(c *placed) {
	if c.gone {
		return
	}
	c.gone = true
	p.all--
	p.unasked(c)
	p.room.Signal()
}

// unasked takes a connection out of those that haven't shown who they are. p.mu is held.
func (p *places) unasked(c *placed) {
	p.asking = slices.DeleteFunc(p.asking, func(a *placed) bool { return a == c })
}

// Close closes the listener, and whoever waits in Accept for a place.
func (p *places) Close() error {
	p.mu.Lock()
	p.done = true
	p.room.Broadcast()
	p.mu.Unlock()
	return p.Listener.Close()
}

// shown says that the connection has shown who it is: from now on it keeps its place until it ends.
func (c *placed) shown() {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	c.p.unasked(c)
}

func (c *placed) Close() error {
	c.p.mu.Lock()
	c.p.forget(c)
	c.p.mu.Unlock()
	return c.Conn.Close()
}

// placeOf is the place of the connection that a request of the people port came on, if it has one.
func placeOf(ctx context.Context) *placed {
	c, _ := ctx.Value(placeKey{}).(*placed)
	return c
}

// addressOf is what the places count as one address: an IPv4 address, or the /64 that an IPv6 address is in, as one
// machine has all of those.
func addressOf(a net.Addr) string {
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return a.String()
	}
	ip := ap.Addr().Unmap()
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.Masked().Addr().String()
		}
	}
	return ip.String()
}

// errPlace is why the listener closed a connection that hadn't shown who it was.
var errPlace = errors.New("it hadn't shown who it is yet, and its place was needed for a newer connection")

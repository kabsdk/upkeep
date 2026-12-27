package server

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
)

// places is a listener that has only so many connections at once. Of them, at most half have not shown who they are yet: on
// the agents' port a finished handshake with a key that the server takes, on the people port a token or a session. Of those, at most half are
// from one address. A connection that would be one too many does not wait behind them, and is not refused: the oldest that
// has not shown who it is goes, of its address or of all, as that one has had the longest time to. So whoever only reaches a
// port takes no place for longer than it takes the next agent or person to come (decision 39). Only when every place is
// taken by one that has shown who it is does a new connection wait, as with netutil.LimitListener.
type places struct {
	net.Listener
	total int
	// closed is told of each connection that went to make room, and waits of each that waits for a place. Neither is
	// called with the lock held.
	closed func(from string)
	waits  func()
	// How many connections of one caller keep their place, or 0 for any number: whoever has more cannot take all of them. The others are
	// like those of somebody who has not shown who they are, but do not count as asking.
	each int

	mu     sync.Mutex
	room   *sync.Cond // a place was given back, or the listener closed
	all    int
	asking []*placed // those that have not shown who they are, the oldest first
	extra  []*placed // those of a caller that has each of them already, the oldest first
	kept   map[string]int
	done   bool
}

func newPlaces(l net.Listener, total int, closed func(from string), waits func()) *places {
	p := &places{Listener: l, total: total, closed: closed, waits: waits}
	p.room = sync.NewCond(&p.mu)
	return p
}

// resize makes it another number of places. Nobody goes for that.
func (p *places) resize(total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.total = total
	p.room.Broadcast()
}

// placed is a connection that has one of the places.
type placed struct {
	net.Conn
	p    *places
	from string // its address, without the port
	gone bool   // its place was given back
	who  string // whose it is, if it keeps its place
	of   string // whose it is, if it is among the extra ones
	end  func() // ends the requests on it
}

// ofIt is a context that ends once the connection has given its place back. Go ends a request's own when it reads that the client has left,
// and after one more byte from the client it does not read.
func (c *placed) ofIt(ctx context.Context) context.Context {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	ctx, c.end = context.WithCancel(ctx)
	return ctx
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
	case len(p.asking) >= max(1, p.total/2):
		out = p.oldest("")
	case p.all >= p.total:
		if out = p.oldest(""); len(p.extra) > 0 {
			out = p.extra[0]
		}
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
			continue // it was closed or a place was given back meanwhile, perhaps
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

// oldest is the oldest connection that has not shown who it is, from this address or from any. p.mu is held.
func (p *places) oldest(from string) *placed {
	for _, a := range p.asking {
		if from == "" || a.from == from {
			return a
		}
	}
	return nil
}

// forget gives a connection's place back, once, and ends what is still at work for it: nobody counts that any more. p.mu is held.
func (p *places) forget(c *placed) {
	if c.gone {
		return
	}
	c.gone = true
	if c.end != nil {
		c.end()
	}
	p.all--
	p.unasked(c)
	if c.who != "" {
		if p.kept[c.who]--; p.kept[c.who] == 0 {
			delete(p.kept, c.who)
		}
		for _, x := range slices.Backward(p.extra) { // the newest of that caller has its place now
			if x.of == c.who {
				p.keep(x, x.of)
				break
			}
		}
	}
	p.room.Signal()
}

// unasked takes a connection out of those that do not keep their place. p.mu is held.
func (p *places) unasked(c *placed) {
	is := func(a *placed) bool { return a == c }
	p.asking, p.extra = slices.DeleteFunc(p.asking, is), slices.DeleteFunc(p.extra, is)
}

// Close closes the listener, and whoever waits in Accept for a place.
func (p *places) Close() error {
	p.mu.Lock()
	p.done = true
	p.room.Broadcast()
	p.mu.Unlock()
	return p.Listener.Close()
}

// shown says that the connection has shown who it is: from now on it keeps its place until it ends, unless that caller has as many as
// one may.
func (c *placed) shown(who string) {
	p := c.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if c.gone || c.who != "" {
		return
	}
	p.keep(c, who)
}

// keep gives a connection a place that it keeps, unless its caller has as many as one may. p.mu is held.
func (p *places) keep(c *placed, who string) {
	p.unasked(c)
	if p.each > 0 && p.kept[who] >= p.each {
		p.extra, c.of = append(p.extra, c), who
		return
	}
	if p.kept == nil {
		p.kept = map[string]int{}
	}
	p.kept[who]++
	c.who = who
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
func addressOf(a net.Addr) string { return hostOf(a.String()) }

func hostOf(from string) string {
	ap, err := netip.ParseAddrPort(from)
	if err != nil {
		return from
	}
	ip := ap.Addr().Unmap()
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.Masked().Addr().String()
		}
	}
	return ip.String()
}

// errPlace is why the listener closed a connection that had not shown who it was.
var errPlace = errors.New("it had not shown who it is yet, or whoever it is has many others, and its place was needed for a newer connection")

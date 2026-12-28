package providershare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// link is one session's byte stream between the two computers. It outlives
// its WebSocket: every message is numbered and kept until the other end has
// said it got it, so after a drop (a sleeping laptop, a Wi-Fi change) both
// ends go on where they were, and nothing is delivered twice. That matters
// most for commands: a call that was sent again would run again.
type link struct {
	mu       sync.Mutex
	out      []frame // sent or waiting, not yet confirmed
	outBytes int
	next     uint64 // number of the last message queued
	seen     uint64 // number of the last message received
	conn     *websocket.Conn
	connDone chan struct{} // closed once conn's loops have ended
	wake     chan struct{}
	closed   bool
	done     chan struct{}
	downAt   time.Time // since when there is no conn

	pr *io.PipeReader
	pw *io.PipeWriter
}

type frame struct {
	N uint64          `json:"n,omitempty"` // this message
	A uint64          `json:"a,omitempty"` // the last one received from the other end
	B json.RawMessage `json:"b,omitempty"`
}

const (
	maxMessage  = 32 << 20
	maxUnsent   = 64 << 20
	pingEvery   = 15 * time.Second
	pingWait    = 15 * time.Second
	ackInterval = time.Second
)

// writeWait is how long a message of n bytes may take: a minute, and more for
// a picture on a slow network, or it would be sent from its start for ever. A
// connection that is dead ends sooner, by its ping.
func writeWait(n int) time.Duration { return time.Minute + time.Duration(n/(16<<10))*time.Second }

// reconnectGrace is how long a session waits for its other end to come back.
// Tests shorten it.
var reconnectGrace = 3 * time.Minute

var errLinkClosed = errors.New("the connection is closed")

func newLink() *link {
	l := &link{wake: make(chan struct{}, 1), done: make(chan struct{}), downAt: time.Now()}
	l.pr, l.pw = io.Pipe()
	return l
}

// Read gives the received messages, one JSON value per line.
func (l *link) Read(p []byte) (int, error) { return l.pr.Read(p) }

// Write queues one message (a JSON value, with or without its newline).
func (l *link) Write(p []byte) (int, error) {
	b := bytes.Clone(bytes.TrimRight(p, "\n"))
	if len(b) > maxMessage {
		return 0, errors.New("the message is too large to send")
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return 0, errLinkClosed
	}
	if l.outBytes+len(b) > maxUnsent {
		l.mu.Unlock()
		l.Close()
		return 0, errLinkClosed
	}
	l.next++
	l.out = append(l.out, frame{N: l.next, B: b})
	l.outBytes += len(b)
	l.mu.Unlock()
	l.poke()
	return len(p), nil
}

func (l *link) poke() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

func (l *link) received() uint64 { l.mu.Lock(); defer l.mu.Unlock(); return l.seen }

// down is how long the link has been without a connection (0: it has one).
func (l *link) down() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		return 0
	}
	return time.Since(l.downAt)
}

func (l *link) confirm(n uint64) {
	i := 0
	for i < len(l.out) && l.out[i].N <= n {
		l.outBytes -= len(l.out[i].B)
		i++
	}
	l.out = l.out[i:]
}

// serve carries the link over conn until conn ends. peerSeen is the last
// message the other end has; what it lacks is sent again.
func (l *link) serve(conn *websocket.Conn, peerSeen uint64) error {
	conn.SetReadLimit(maxMessage + 4096)
	l.mu.Lock()
	for l.conn != nil { // a newer connection takes over from a stale one
		old, gone := l.conn, l.connDone
		l.mu.Unlock()
		_ = old.CloseNow()
		<-gone
		l.mu.Lock()
	}
	if l.closed {
		l.mu.Unlock()
		_ = conn.CloseNow()
		return errLinkClosed
	}
	l.confirm(peerSeen)
	if len(l.out) > 0 && l.out[0].N != peerSeen+1 || peerSeen > l.next {
		l.mu.Unlock()
		_ = conn.CloseNow()
		l.Close()
		return errors.New("the two ends no longer agree on what was sent")
	}
	gone := make(chan struct{})
	l.conn, l.connDone = conn, gone
	l.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); defer cancel(); l.writeLoop(ctx, conn, peerSeen) }()
	go func() { defer wg.Done(); defer cancel(); pingLoop(ctx, conn) }()
	err := l.readLoop(ctx, conn)
	cancel()
	_ = conn.CloseNow()
	wg.Wait()

	l.mu.Lock()
	l.conn, l.downAt = nil, time.Now()
	l.mu.Unlock()
	close(gone)
	return err
}

func (l *link) readLoop(ctx context.Context, conn *websocket.Conn) error {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var f frame
		if err := json.Unmarshal(data, &f); err != nil {
			return err
		}
		l.mu.Lock()
		l.confirm(f.A)
		fresh := f.N == l.seen+1
		if fresh {
			l.seen = f.N
		}
		gap := f.N > l.seen
		l.mu.Unlock()
		if gap {
			return errors.New("a message is missing")
		}
		if fresh {
			// One write per line: a reader that is busy holds the sender back.
			if _, err := l.pw.Write(append(f.B, 0x0a)); err != nil {
				return err
			}
		}
	}
}

func (l *link) writeLoop(ctx context.Context, conn *websocket.Conn, sent uint64) {
	tick := time.NewTicker(ackInterval)
	defer tick.Stop()
	var acked uint64
	for {
		l.mu.Lock()
		var f frame
		for _, x := range l.out {
			if x.N > sent {
				f = x
				break
			}
		}
		f.A = l.seen
		l.mu.Unlock()
		if f.N == 0 {
			select {
			case <-ctx.Done():
				return
			case <-l.wake:
				continue
			case <-tick.C:
				if f.A == acked {
					continue
				}
			}
		}
		b, _ := json.Marshal(f)
		wctx, cancel := context.WithTimeout(ctx, writeWait(len(b)))
		err := conn.Write(wctx, websocket.MessageText, b)
		cancel()
		if err != nil {
			_ = conn.CloseNow()
			return
		}
		acked = f.A
		if f.N > 0 {
			sent = f.N
		}
	}
}

// pingLoop ends a connection whose other end no longer answers.
func pingLoop(ctx context.Context, conn *websocket.Conn) {
	t := time.NewTicker(pingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, pingWait)
			err := conn.Ping(pctx)
			cancel()
			if err != nil {
				_ = conn.CloseNow()
				return
			}
		}
	}
}

// flush waits until everything queued has been confirmed, at most d.
func (l *link) flush(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		l.mu.Lock()
		empty := len(l.out) == 0 || l.closed
		l.mu.Unlock()
		if empty {
			return
		}
	}
}

// Close ends the link for good.
func (l *link) Close() error { return l.closeWith(websocket.StatusNormalClosure, "") }

func (l *link) closeWith(code websocket.StatusCode, reason string) error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	conn := l.conn
	l.mu.Unlock()
	close(l.done)
	_ = l.pw.CloseWithError(io.EOF)
	_ = l.pr.CloseWithError(errLinkClosed)
	if conn != nil {
		go func() { _ = conn.Close(code, reason) }()
	}
	return nil
}

// Package ptpip is MTP over TCP: PTP/IP, CIPA DC-005. Two connections make one link, for requests and for events.
// It has no password and no encryption, that is how the protocol is.
package ptpip

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/ron-ytsma/gooh-mtp/mtp"
)

const Port = 15740

// Kinds of packet.
const (
	initCommand    = 1
	initCommandAck = 2
	initEvent      = 3
	initEventAck   = 4
	initFail       = 5
	request        = 6
	response       = 7
	event          = 8
	startData      = 9
	data           = 10
	cancel         = 11
	endData        = 12
	ping           = 13
	pong           = 14

	version = 0x00010000
)

type Listener struct {
	Name string
	GUID [16]byte

	mu    sync.Mutex
	last  uint32
	links map[uint32]*link // that wait for their second connection
}

// Run takes PCs until the listener is closed.
func (l *Listener) Run(n net.Listener, s *mtp.Server) error {
	l.links = map[uint32]*link{}
	for {
		c, err := n.Accept()
		if err != nil {
			return err
		}
		go func() {
			taken, err := l.greet(c, s)
			if !taken {
				c.Close()
			}
			if err != nil && !errors.Is(err, io.EOF) {
				log.Printf("tcp: %v: %v", c.RemoteAddr(), err)
			}
		}()
	}
}

// greet finds out which of the two connections this is. taken: the other one closes it.
func (l *Listener) greet(c net.Conn, s *mtp.Server) (taken bool, err error) {
	k := &link{c: c, r: bufio.NewReaderSize(c, 64<<10), w: bufio.NewWriterSize(c, 128<<10), ready: make(chan net.Conn, 1)}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	kind, n, err := k.head()
	if err != nil {
		return false, err
	}
	if n > 1024 {
		return false, fmt.Errorf("not PTP/IP")
	}
	b := make([]byte, n)
	if _, err = io.ReadFull(k.r, b); err != nil {
		return false, err
	}
	switch {
	case kind == initCommand && n >= 16:
		l.mu.Lock()
		l.last++
		id := l.last
		l.links[id] = k
		l.mu.Unlock()
		defer func() {
			l.mu.Lock()
			delete(l.links, id)
			l.mu.Unlock()
			select {
			case late := <-k.ready:
				late.Close()
			default:
			}
		}()
		p := binary.LittleEndian.AppendUint32(nil, id)
		p = append(p, l.GUID[:]...)
		for _, u := range append(utf16.Encode([]rune(l.Name)), 0) {
			p = binary.LittleEndian.AppendUint16(p, u)
		}
		if err = k.send(initCommandAck, binary.LittleEndian.AppendUint32(p, version)); err != nil {
			return false, err
		}
		select {
		case k.ev = <-k.ready:
		case <-time.After(10 * time.Second):
			return false, errors.New("no connection for the events")
		}
		defer k.ev.Close()
		go func() { // it is gone when one of the two is
			k.watchEvents()
			c.Close()
		}()
		c.SetDeadline(time.Time{})
		log.Printf("tcp: %v connected", c.RemoteAddr())
		err = s.Serve(k)
		log.Printf("tcp: %v disconnected", c.RemoteAddr())
		if errors.Is(err, net.ErrClosed) {
			err = nil
		}
		return false, err
	case kind == initEvent && n >= 4:
		id := binary.LittleEndian.Uint32(b)
		l.mu.Lock()
		first := l.links[id]
		delete(l.links, id)
		l.mu.Unlock()
		if first == nil {
			return false, k.send(initFail, []byte{1, 0, 0, 0})
		}
		if err = k.send(initEventAck, nil); err != nil {
			return false, err
		}
		c.SetDeadline(time.Time{})
		first.ready <- c
		return true, nil
	}
	return false, fmt.Errorf("not PTP/IP")
}

type link struct {
	c     net.Conn
	r     *bufio.Reader
	w     *bufio.Writer
	ready chan net.Conn
	ev    net.Conn
	evMu  sync.Mutex
}

func (l *link) head() (kind uint32, size int64, err error) {
	var h [8]byte
	if _, err = io.ReadFull(l.r, h[:]); err != nil {
		return
	}
	n := binary.LittleEndian.Uint32(h[:])
	if n < 8 {
		return 0, 0, fmt.Errorf("packet of %d bytes", n)
	}
	return binary.LittleEndian.Uint32(h[4:]), int64(n) - 8, nil
}

func packet(kind uint32, size int) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(size+8))
	return binary.LittleEndian.AppendUint32(b, kind)
}

func (l *link) send(kind uint32, b []byte) error {
	l.w.Write(packet(kind, len(b)))
	l.w.Write(b)
	return l.w.Flush()
}

func (l *link) watchEvents() {
	b := make([]byte, 64)
	for {
		if _, err := io.ReadFull(l.ev, b[:8]); err != nil {
			return
		}
		n := binary.LittleEndian.Uint32(b)
		if n < 8 || n > uint32(len(b)) {
			return
		}
		if _, err := io.ReadFull(l.ev, b[8:n]); err != nil {
			return
		}
		if binary.LittleEndian.Uint32(b[4:]) == ping {
			l.evMu.Lock()
			l.ev.Write(packet(pong, 0))
			l.evMu.Unlock()
		}
	}
}

// small reads the rest of a packet that cannot be big.
func (l *link) small(n int64) ([]byte, error) {
	if n > 64 {
		return nil, fmt.Errorf("packet of %d bytes", n)
	}
	b := make([]byte, 64) // zeros after the end
	_, err := io.ReadFull(l.r, b[:n])
	return b, err
}

func (l *link) Next() (mtp.Request, error) {
	le := binary.LittleEndian
	for {
		kind, n, err := l.head()
		if err != nil {
			return mtp.Request{}, err
		}
		if kind != request {
			if kind == ping {
				if err = l.send(pong, nil); err != nil {
					return mtp.Request{}, err
				}
			}
			// data of a request that was refused, a cancel that is too late
			if _, err = io.CopyN(io.Discard, l.r, n); err != nil {
				return mtp.Request{}, err
			}
			continue
		}
		b, err := l.small(n)
		if err != nil {
			return mtp.Request{}, err
		}
		q := mtp.Request{Op: le.Uint16(b[4:]), ID: le.Uint32(b[6:])}
		for at := 10; at+4 <= int(n) && len(q.Params) < 5; at += 4 {
			q.Params = append(q.Params, le.Uint32(b[at:]))
		}
		return q, nil
	}
}

func (l *link) Receive(q mtp.Request, w io.Writer, hint int64) (got, promised int64, err error) {
	promised = -1
	for {
		kind, n, err := l.head()
		if err != nil {
			return got, promised, err
		}
		switch kind {
		case startData:
			b, err := l.small(n)
			if err != nil {
				return got, promised, err
			}
			promised = int64(binary.LittleEndian.Uint64(b[4:]))
		case data, endData:
			if n < 4 {
				return got, promised, fmt.Errorf("data packet of %d bytes", n)
			}
			if _, err = l.r.Discard(4); err != nil {
				return got, promised, err
			}
			m, err := io.CopyN(w, l.r, n-4)
			got += m
			if err != nil {
				return got, promised, err
			}
			if kind == endData {
				return got, promised, nil
			}
		case cancel:
			_, err = l.small(n)
			return got, promised, l.cancelled(q, err)
		default:
			return got, promised, fmt.Errorf("packet %d in the middle of data", kind)
		}
	}
}

// cancelled: on TCP the PC does wait for a response.
func (l *link) cancelled(q mtp.Request, err error) error {
	if err == nil {
		err = l.Respond(q, 0x201F)
	}
	if err != nil {
		return err
	}
	return mtp.ErrCancelled
}

func (l *link) Send(q mtp.Request, r io.Reader, size int64) error {
	le := binary.LittleEndian
	id := le.AppendUint32(nil, q.ID)
	if err := l.send(startData, le.AppendUint64(id[:4:4], uint64(size))); err != nil {
		return err
	}
	// a cancel comes while we are sending
	stop, watching := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watching)
		if b, err := l.r.Peek(8); err == nil && le.Uint32(b[4:]) == cancel {
			close(stop)
		}
	}()
	defer func() {
		l.c.SetReadDeadline(time.Now())
		<-watching
		l.c.SetReadDeadline(time.Time{})
	}()
	const part = 64 << 10
	for {
		n := min(size, part)
		kind := uint32(data)
		if size == n {
			kind = endData
		}
		l.w.Write(packet(kind, int(n)+4))
		l.w.Write(id)
		if _, err := io.CopyN(l.w, r, n); err != nil {
			return err
		}
		if size -= n; size == 0 {
			return l.w.Flush()
		}
		select {
		case <-stop:
			l.w.Write(packet(endData, 4))
			l.w.Write(id)
			kind, n, err := l.head()
			if err == nil && kind == cancel {
				_, err = l.small(n)
			}
			return l.cancelled(q, err)
		default:
		}
	}
}

func (l *link) Respond(q mtp.Request, code uint16, params ...uint32) error {
	return l.send(response, message(code, q.ID, params))
}

func message(code uint16, id uint32, params []uint32) []byte {
	b := binary.LittleEndian.AppendUint16(nil, code)
	b = binary.LittleEndian.AppendUint32(b, id)
	for _, p := range params {
		b = binary.LittleEndian.AppendUint32(b, p)
	}
	return b
}

func (l *link) Event(code uint16, id uint32, params ...uint32) {
	m := message(code, id, params)
	l.evMu.Lock()
	defer l.evMu.Unlock()
	l.ev.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)) // somebody who does not read has to go
	if _, err := l.ev.Write(append(packet(event, len(m)), m...)); err != nil {
		l.ev.Close()
	}
}

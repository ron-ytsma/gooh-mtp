// Package usb is MTP over a USB cable, with FunctionFS of the Linux kernel.
package usb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ron-ytsma/gooh-mtp/mtp"
)

const (
	block  = 128 << 10 // bytes in one transfer
	flight = 8         // transfers at the same time
)

// Function is the USB function: three endpoints, and the control messages of ep0.
type Function struct {
	ep0, in, out, intr int
	aio                *aio
	ops                [flight]*op
	first              *op // for one packet: a request, or the start of data

	mu    sync.Mutex
	link  *link
	links chan *link
	busy  bool // a request is not answered yet
}

// Open tells the kernel what we are. After this the USB device can be connected to its controller.
func Open(dir string) (*Function, error) {
	f := &Function{links: make(chan *link, 1)}
	var err error
	open := func(name string, flags int) (fd int) {
		if err == nil {
			if fd, err = syscall.Open(dir+"/"+name, syscall.O_RDWR|syscall.O_CLOEXEC|flags, 0); err != nil {
				err = fmt.Errorf("%s/%s: %w", dir, name, err)
			}
		}
		return
	}
	f.ep0 = open("ep0", syscall.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	for _, b := range [][]byte{descriptors(), texts()} {
		if _, err = syscall.Write(f.ep0, b); err != nil {
			return nil, fmt.Errorf("%s/ep0: %w", dir, err)
		}
	}
	// not waiting: before the PC is there an endpoint would block for ever
	f.in, f.out, f.intr = open("ep1", syscall.O_NONBLOCK), open("ep2", syscall.O_NONBLOCK), open("ep3", syscall.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	if f.aio, err = newAIO(); err != nil {
		return nil, fmt.Errorf("io_setup: %w", err)
	}
	for i := range f.ops {
		if f.ops[i], err = f.aio.newOp(block); err != nil {
			return nil, err
		}
	}
	if f.first, err = f.aio.newOp(4096); err != nil {
		return nil, err
	}
	go f.control()
	return f, nil
}

// Run serves one PC after the other.
func (f *Function) Run(s *mtp.Server) error {
	for l := range f.links {
		for !l.isGone() {
			err := s.Serve(l)
			for i := 0; i < 20 && !l.isGone(); i++ { // the kernel tells it a bit later than the endpoint
				time.Sleep(10 * time.Millisecond)
			}
			if !l.isGone() {
				log.Printf("usb: starting again after: %v", err)
			}
		}
	}
	return errors.New("usb: the function is gone")
}

// descriptors for the three speeds: USB "still image" interface 6/1/1, that is what a PC knows as MTP.
func descriptors() []byte {
	le := binary.LittleEndian
	var body []byte
	var counts []uint32
	for _, s := range []struct {
		bulk     uint16
		interval byte
		super    bool
	}{{64, 10, false}, {512, 7, false}, {1024, 7, true}} { // interval: about 10 ms
		n := uint32(1)
		body = append(body, 9, 4, 0, 0, 3, 6, 1, 1, 1)
		for _, e := range []struct {
			addr, kind byte
			size       uint16
			interval   byte
			burst      byte
		}{{0x81, 2, s.bulk, 0, 15}, {0x02, 2, s.bulk, 0, 15}, {0x83, 3, 28, s.interval, 0}} {
			body = le.AppendUint16(append(body, 7, 5, e.addr, e.kind), e.size)
			body = append(body, e.interval)
			n++
			if s.super {
				per := uint16(0)
				if e.kind == 3 {
					per = e.size
				}
				body = le.AppendUint16(append(body, 6, 0x30, e.burst, 0), per)
				n++
			}
		}
		counts = append(counts, n)
	}
	head := le.AppendUint32(nil, 3) // FUNCTIONFS_DESCRIPTORS_MAGIC_V2
	head = le.AppendUint32(head, uint32(12+12+len(body)))
	head = le.AppendUint32(head, 1|2|4) // full, high and super speed
	for _, c := range counts {
		head = le.AppendUint32(head, c)
	}
	return append(head, body...)
}

// texts: the name of the interface. "MTP" is what programs look for.
func texts() []byte {
	le := binary.LittleEndian
	s := append(le.AppendUint16(nil, 0x409), "MTP\x00"...)
	h := le.AppendUint32(nil, 2) // FUNCTIONFS_STRINGS_MAGIC
	h = le.AppendUint32(h, uint32(16+len(s)))
	h = le.AppendUint32(h, 1)
	h = le.AppendUint32(h, 1)
	return append(h, s...)
}

// Events of ep0.
const (
	evBind = iota
	evUnbind
	evEnable
	evDisable
	evSetup
)

// Requests of the still image class.
const (
	reqCancel = 0x64
	reqReset  = 0x66
	reqStatus = 0x67
)

type pollFd struct {
	fd              int32
	events, revents int16
}

func (f *Function) control() {
	b := make([]byte, 12*4)
	for {
		// First wait, then read. A read that waits keeps a lock in the kernel, and then the USB device
		// cannot be taken apart: whoever does that hangs until this program is gone.
		wait := pollFd{fd: int32(f.ep0), events: 1} // POLLIN
		syscall.Syscall6(syscall.SYS_PPOLL, uintptr(unsafe.Pointer(&wait)), 1, 0, 0, 0, 0)
		n, err := syscall.Read(f.ep0, b)
		if err == syscall.EINTR || err == syscall.EAGAIN || err == syscall.EIDRM {
			continue // EIDRM: the PC gave up on its last question
		}
		if err != nil {
			log.Printf("usb: ep0: %v", err)
			f.hangUp()
			close(f.links)
			return
		}
		for e := b[:n]; len(e) >= 12; e = e[12:] {
			switch e[8] {
			case evEnable:
				f.connect()
			case evDisable, evUnbind:
				f.hangUp()
			case evSetup:
				f.setup(e[:8])
			}
		}
	}
}

func (f *Function) connect() {
	f.hangUp()
	size := 512
	var desc [9]byte // usb_endpoint_descriptor
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(f.in), 0x80096782, uintptr(unsafe.Pointer(&desc))); e == 0 {
		size = int(binary.LittleEndian.Uint16(desc[4:]))
	}
	l := &link{f: f, packet: size, gone: make(chan struct{}), cancel: make(chan struct{}, 1), events: make(chan []byte, 256)}
	f.mu.Lock()
	f.link = l
	f.mu.Unlock()
	log.Printf("usb: connected, packets of %d bytes", size)
	go l.sendEvents()
	select {
	case <-f.links: // one that nobody took
	default:
	}
	f.links <- l
}

func (f *Function) hangUp() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.link != nil {
		close(f.link.gone)
		f.link = nil
		log.Print("usb: disconnected")
	}
}

func (f *Function) setup(q []byte) {
	length := int(binary.LittleEndian.Uint16(q[6:]))
	toPC := q[0]&0x80 != 0
	buf := make([]byte, max(length, 1))
	switch {
	case q[1] == reqCancel && !toPC:
		n, _ := syscall.Read(f.ep0, buf[:length])
		if n >= 6 && binary.LittleEndian.Uint16(buf) == mtp.EventCancelTransaction {
			f.stop()
		}
	case q[1] == reqReset && !toPC:
		syscall.Read(f.ep0, buf[:0])
		f.stop()
	case q[1] == reqStatus && toPC:
		code := uint16(mtp.OK)
		f.mu.Lock()
		if f.link != nil && len(f.link.cancel) > 0 {
			code = 0x2019 // busy, with stopping
		}
		f.mu.Unlock()
		b := binary.LittleEndian.AppendUint16([]byte{4, 0}, code)
		syscall.Write(f.ep0, b[:min(4, length)])
	case toPC: // not known: the wrong direction is how FunctionFS says no
		syscall.Read(f.ep0, buf[:0])
	default:
		syscall.Write(f.ep0, buf[:0])
	}
}

// stop the request that is not answered yet. There is only one at a time, so its number does not matter.
func (f *Function) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.link == nil || !f.busy {
		return
	}
	select {
	case f.link.cancel <- struct{}{}:
	default:
	}
}

// link is one connection, from the moment that the PC configures us until it is gone.
type link struct {
	f      *Function
	packet int
	gone   chan struct{}
	cancel chan struct{}
	events chan []byte
}

func (l *link) isGone() bool {
	select {
	case <-l.gone:
		return true
	default:
		return false
	}
}

var errGone = errors.New("the PC is gone")

// Kinds of container.
const (
	command  = 1
	data     = 2
	response = 3
	event    = 4
	headSize = 12
)

func header(b []byte, size int64, kind, code uint16, id uint32) {
	le := binary.LittleEndian
	le.PutUint32(b, uint32(min(size+headSize, 0xFFFFFFFF)))
	le.PutUint16(b[4:], kind)
	le.PutUint16(b[6:], code)
	le.PutUint32(b[8:], id)
}

func container(kind, code uint16, id uint32, params []uint32) []byte {
	b := make([]byte, headSize)
	header(b, int64(4*len(params)), kind, code, id)
	for _, p := range params {
		b = binary.LittleEndian.AppendUint32(b, p)
	}
	return b
}

// busy from a request until the next one. A cancel can also come while the response waits for the PC.
func (l *link) busy(b bool) {
	l.f.mu.Lock()
	l.f.busy = b
	select { // too late, or for the one before
	case <-l.cancel:
	default:
	}
	l.f.mu.Unlock()
}

func (l *link) submit(o *op, fd int, kind uint16, size int) error {
	if l.isGone() {
		return errGone
	}
	return l.f.aio.submit(o, fd, kind, size)
}

// wait for a block. When the PC cancels or is gone, everything that is still on its way is stopped.
func (l *link) wait(o *op) error {
	var why error
	select {
	case <-o.done:
		o.busy = false
		if o.err == nil {
			return nil
		}
		why = o.err
	case <-l.gone:
		why = errGone
	case <-l.cancel:
		why = mtp.ErrCancelled
	}
	l.stopAll()
	if why == mtp.ErrCancelled {
		// FUNCTIONFS_FIFO_FLUSH: also what the hardware still has
		syscall.Syscall(syscall.SYS_IOCTL, uintptr(l.f.in), 0x6702, 0)
		syscall.Syscall(syscall.SYS_IOCTL, uintptr(l.f.out), 0x6702, 0)
	}
	return why
}

func (l *link) stopAll() {
	l.f.aio.cancel(l.f.first)
	for i := len(l.f.ops) - 1; i >= 0; i-- { // the last one first, so no other takes its data
		l.f.aio.cancel(l.f.ops[i])
	}
	for _, o := range append(l.f.ops[:], l.f.first) {
		if o.busy {
			<-o.done
			o.busy = false
		}
	}
}

// packetIn reads one packet.
func (l *link) packetIn() ([]byte, error) {
	o := l.f.first
	if !o.busy { // or it is waiting already, see ahead
		if err := l.submit(o, l.f.out, opRead, l.packet); err != nil {
			return nil, err
		}
	}
	if err := l.wait(o); err != nil {
		return nil, err
	}
	return o.buf[:o.n], nil
}

// ahead starts to read before we answer. After data that ends with a full packet a PC sends an empty one, some do it
// always, some never. It takes our response only when that is gone. What comes is either that or the next request.
func (l *link) ahead() error { return l.submit(l.f.first, l.f.out, opRead, l.packet) }

func (l *link) Next() (mtp.Request, error) {
	le := binary.LittleEndian
	l.busy(false)
	for {
		b, err := l.packetIn()
		if err != nil {
			return mtp.Request{}, err
		}
		if len(b) < headSize {
			continue // the empty packet at the end of data that filled its last one
		}
		size, kind := le.Uint32(b), le.Uint16(b[4:])
		if kind == data { // of a request that we refused already
			if _, err := l.body(b, io.Discard, -1); err != nil {
				return mtp.Request{}, err
			}
			continue
		}
		if kind != command || int(size) != len(b) {
			log.Printf("usb: not a request: % x", b[:min(len(b), 32)])
			continue
		}
		q := mtp.Request{Op: le.Uint16(b[6:]), ID: le.Uint32(b[8:])}
		for p := b[headSize:]; len(p) >= 4 && len(q.Params) < 5; p = p[4:] {
			q.Params = append(q.Params, le.Uint32(p))
		}
		l.busy(true)
		return q, nil
	}
}

func (l *link) Receive(q mtp.Request, w io.Writer, hint int64) (got, promised int64, err error) {
	// one packet has the size of all. Asking for more could wait for ever, a full packet is no end
	b, err := l.packetIn()
	if err == nil && len(b) == 0 {
		b, err = l.packetIn()
	}
	if err != nil {
		return 0, 0, err
	}
	le := binary.LittleEndian
	if len(b) < headSize || le.Uint16(b[4:]) != data {
		return 0, 0, fmt.Errorf("no data after request %#x: % x", q.Op, b[:min(len(b), 32)])
	}
	promised = int64(le.Uint32(b)) - headSize
	if le.Uint32(b) == 0xFFFFFFFF { // more than 4 GB
		promised = hint
		if hint < 0xFFFFFFFF-headSize {
			promised = -1
		}
	}
	if got, err = l.body(b, w, promised); err == nil {
		err = l.ahead()
	}
	return got, promised, err
}

// body takes the data of a container of which the first packet is there already. promised -1: what the header says.
func (l *link) body(first []byte, w io.Writer, promised int64) (got int64, err error) {
	if size := binary.LittleEndian.Uint32(first); promised < 0 && size != 0xFFFFFFFF {
		promised = int64(size) - headSize
	}
	short := len(first) < l.packet
	first = first[headSize:]
	got = int64(len(first))
	if _, err = w.Write(first); err != nil {
		return got, err
	}
	// some PCs send the header alone, in a packet of its own
	if short && (got > 0 || promised == 0) {
		return got, nil
	}
	if promised < 0 { // no size: until a short packet, so one at a time
		for {
			o := l.f.ops[0]
			if err = l.submit(o, l.f.out, opRead, block); err != nil {
				return got, err
			}
			if err = l.wait(o); err != nil {
				return got, err
			}
			b := o.buf[:o.n]
			got += int64(len(b))
			if _, err = w.Write(b); err != nil {
				return got, err
			}
			if len(b) < block {
				return got, nil
			}
		}
	}
	asked := got
	var sizes [flight]int
	head, tail := 0, 0
	for got < promised {
		for tail-head < flight && asked < promised {
			n := int(min(block, promised-asked))
			o := l.f.ops[tail%flight]
			// whole packets: when the PC sends more than it said that is no crash
			if err = l.submit(o, l.f.out, opRead, (n+l.packet-1)/l.packet*l.packet); err != nil {
				l.stopAll()
				return got, err
			}
			sizes[tail%flight] = n
			asked += int64(n)
			tail++
		}
		o := l.f.ops[head%flight]
		if err = l.wait(o); err != nil {
			return got, err
		}
		got += int64(o.n)
		if _, err = w.Write(o.buf[:o.n]); err != nil {
			l.stopAll()
			return got, err
		}
		if o.n != sizes[head%flight] { // it ended early
			l.stopAll()
			return got, nil
		}
		head++
	}
	return got, nil
}

func (l *link) Send(q mtp.Request, r io.Reader, size int64) error {
	total := size + headSize
	left := total
	head, tail := 0, 0
	end := total%int64(l.packet) == 0 // then an empty packet says that it is all
	for left > 0 || end || head < tail {
		for tail-head < flight && (left > 0 || end) {
			o := l.f.ops[tail%flight]
			n := int(min(block, left))
			if n == 0 {
				end = false
			} else {
				b := o.buf[:n]
				if left == total {
					header(b, size, data, q.Op, q.ID)
					b = b[headSize:]
				}
				if _, err := io.ReadFull(r, b); err != nil {
					l.stopAll()
					return err
				}
			}
			if err := l.submit(o, l.f.in, opWrite, n); err != nil {
				l.stopAll()
				return err
			}
			left -= int64(n)
			tail++
		}
		if err := l.wait(l.f.ops[head%flight]); err != nil {
			return err
		}
		head++
	}
	return nil
}

func (l *link) Respond(q mtp.Request, code uint16, params ...uint32) error {
	o := l.f.ops[0]
	n := copy(o.buf, container(response, code, q.ID, params))
	if err := l.submit(o, l.f.in, opWrite, n); err != nil {
		return err
	}
	return l.wait(o)
}

func (l *link) Event(code uint16, id uint32, params ...uint32) {
	select {
	case l.events <- container(event, code, id, params):
	default: // nobody reads them
	}
}

func (l *link) sendEvents() {
	o, err := l.f.aio.newOp(64)
	if err != nil {
		return
	}
	defer syscall.Munmap(o.mem)
	for {
		select {
		case <-l.gone:
			return
		case b := <-l.events:
			if l.submit(o, l.f.intr, opWrite, copy(o.buf, b)) != nil {
				return
			}
			select {
			case <-o.done:
			case <-l.gone:
				l.f.aio.cancel(o)
				<-o.done
				return
			}
		}
	}
}

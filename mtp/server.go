// Package mtp is the device side ("responder") of the Media Transfer Protocol: a PC browses, reads and
// writes folders of this machine. It knows nothing about cables, a Link brings the messages.
package mtp

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Request is an operation that the PC asks for.
type Request struct {
	Op     uint16
	ID     uint32 // of the transaction
	Params []uint32
}

func (r Request) param(i int) uint32 {
	if i < len(r.Params) {
		return r.Params[i]
	}
	return 0
}

// Link is a connection to one PC. A transport makes it: USB, TCP, ...
// The calls come from one goroutine, except Event.
type Link interface {
	// Next waits for a request.
	Next() (Request, error)
	// Send gives size bytes of r to the PC, as the data of a request.
	Send(q Request, r io.Reader, size int64) error
	// Receive writes the data that the PC sends to w. hint is the expected size, or -1.
	// It returns how many bytes came and how many the PC promised (-1: it did not say).
	Receive(q Request, w io.Writer, hint int64) (got, promised int64, err error)
	// Respond ends a request.
	Respond(q Request, code uint16, params ...uint32) error
	// Event tells the PC something that it did not ask for. It does not wait.
	Event(code uint16, id uint32, params ...uint32)
}

// ErrCancelled: the PC stopped this request halfway, the link is still good.
var ErrCancelled = errors.New("cancelled by the PC")

// Device is how the PC names us.
type Device struct {
	Manufacturer, Model, Version, Serial, Name string
}

// Server has the storages, and a session for each link.
type Server struct {
	dev      Device
	tree     *tree
	Verbose  bool
	Changed  func() // a PC changed something. Must not wait
	mu       sync.Mutex
	sessions map[*Session]bool
}

// Session is what we know of one PC.
type Session struct {
	*Server
	link    Link
	mu      sync.Mutex // id, it is read for events
	id      uint32     // 0: not open
	partner string
	next    *incoming
}

// incoming is a file that was announced, its data comes with the next request.
type incoming struct {
	parent *node
	name   string
	size   int64 // -1: more than 4 GB
	mtime  time.Time
	handle uint32
	empty  *node // size 0, it is there already
}

func NewServer(d Device, storages []Storage) (*Server, error) {
	s := &Server{dev: d, tree: newTree(storages), sessions: map[*Session]bool{}}
	s.tree.changed = s.tell
	if err := s.tree.startWatch(); err != nil {
		log.Printf("changes made here are not reported to the PC: %v", err)
	}
	return s, nil
}

// tell sends an event to all PCs, except the one that made the change.
func (s *Server) tell(from *Session, event uint16, handle uint32) {
	if from != nil && s.Changed != nil {
		s.Changed()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.sessions {
		c.mu.Lock()
		open := c.id != 0
		c.mu.Unlock()
		if c != from && open {
			c.link.Event(event, 0, handle)
		}
	}
}

// Serve handles a link until it is gone.
func (s *Server) Serve(l Link) error {
	c := &Session{Server: s, link: l}
	s.mu.Lock()
	s.sessions[c] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.sessions, c)
		s.mu.Unlock()
	}()
	for {
		q, err := l.Next()
		if errors.Is(err, ErrCancelled) {
			continue
		}
		if err != nil {
			return err
		}
		start := time.Now()
		code, params, err := c.handle(q)
		if s.Verbose {
			log.Printf("%#04x %x: %#04x %x %v %v", q.Op, q.Params, code, params, time.Since(start).Round(time.Microsecond), errText(err))
		}
		if errors.Is(err, ErrCancelled) {
			continue // the PC does not wait for a response
		}
		if err == nil {
			err = l.Respond(q, code, params...)
		}
		if err != nil && !errors.Is(err, ErrCancelled) {
			return err
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// keep takes data until something goes wrong with it, and then the rest without using it: the PC sends all of it anyway.
type keep struct {
	w   io.Writer
	err error
}

func (k *keep) Write(b []byte) (int, error) {
	if k.err == nil {
		_, k.err = k.w.Write(b)
	}
	return len(b), nil
}

// limited is a dataset in memory, nobody needs a big one.
type limited struct{ bytes.Buffer }

func (l *limited) Write(b []byte) (int, error) {
	if l.Len()+len(b) > 1<<20 {
		return 0, errors.New("dataset is too big")
	}
	return l.Buffer.Write(b)
}

func (c *Session) dataset(q Request) (*decoder, error) {
	var b limited
	k := &keep{w: &b}
	if _, _, err := c.link.Receive(q, k, -1); err != nil {
		return nil, err
	}
	return &decoder{b: b.Bytes(), err: k.err}, nil
}

func (c *Session) reply(q Request, b []byte) error {
	return c.link.Send(q, bytes.NewReader(b), int64(len(b)))
}

var operations = []uint16{
	OpGetDeviceInfo, OpOpenSession, OpCloseSession, OpGetStorageIDs, OpGetStorageInfo, OpGetNumObjects,
	OpGetObjectHandles, OpGetObjectInfo, OpGetObject, OpDeleteObject, OpSendObjectInfo, OpSendObject, OpResetDevice,
	OpGetDevicePropDesc, OpGetDevicePropValue, OpSetDevicePropValue, OpMoveObject, OpCopyObject, OpGetPartialObject,
	OpGetObjectPropsSupported, OpGetObjectPropDesc, OpGetObjectPropValue, OpSetObjectPropValue, OpGetObjectPropList,
	OpSetObjectPropList, OpSendObjectPropList, OpGetObjectReferences,
	OpGetPartialObject64, OpSendPartialObject, OpTruncateObject, OpBeginEditObject, OpEndEditObject,
}

// handle does one request. An error is a problem of the link, what the PC did wrong is in the code.
func (c *Session) handle(q Request) (uint16, []uint32, error) {
	next := c.next
	if q.Op != OpSendObject {
		c.next = nil // D.2.12: only the very next request can bring the data
	}
	if c.id == 0 && q.Op != OpGetDeviceInfo && q.Op != OpOpenSession {
		return c.refuse(q, SessionNotOpen)
	}
	switch q.Op {
	case OpGetDeviceInfo:
		return OK, nil, c.reply(q, c.deviceInfo())
	case OpOpenSession:
		if c.id != 0 {
			return SessionAlreadyOpen, []uint32{c.id}, nil
		}
		if q.param(0) == 0 {
			return InvalidParameter, nil, nil
		}
		c.open(q.param(0))
		return OK, nil, nil
	case OpCloseSession, OpResetDevice:
		c.open(0)
		return OK, nil, nil
	case OpGetStorageIDs:
		var ids []uint32
		for _, s := range c.tree.stores {
			if s.present() {
				ids = append(ids, s.storeID)
			}
		}
		var e encoder
		e.handles(ids)
		return OK, nil, c.reply(q, e.b)
	case OpGetStorageInfo:
		b, code := c.storageInfo(q.param(0))
		return c.answer(q, b, code)
	case OpGetNumObjects, OpGetObjectHandles:
		c.tree.mu.Lock()
		h, code := c.tree.find(q.param(0), q.param(1), q.param(2))
		c.tree.mu.Unlock()
		if q.Op == OpGetNumObjects && code == OK {
			return OK, []uint32{uint32(len(h))}, nil
		}
		var e encoder
		e.handles(h)
		return c.answer(q, e.b, code)
	case OpGetObjectInfo:
		b, code := c.objectInfo(q.param(0))
		return c.answer(q, b, code)
	case OpGetObject:
		return c.read(q, 0, all, true)
	case OpGetPartialObject:
		return c.read(q, int64(q.param(1)), q.param(2), false)
	case OpGetPartialObject64:
		return c.read(q, offset(q), q.param(3), false)
	case OpSendObjectInfo:
		return c.sendObjectInfo(q)
	case OpSendObjectPropList:
		return c.sendObjectPropList(q)
	case OpSendObject:
		return c.sendObject(q, next)
	case OpDeleteObject:
		return c.delete(q.param(0)), nil, nil
	case OpMoveObject, OpCopyObject:
		return c.relocate(q)
	case OpGetDevicePropDesc, OpGetDevicePropValue:
		b, code := c.deviceProp(uint16(q.param(0)), q.Op == OpGetDevicePropDesc)
		return c.answer(q, b, code)
	case OpSetDevicePropValue:
		return c.setDeviceProp(q)
	case OpGetObjectPropsSupported:
		var e encoder
		e.codes(propCodes())
		return OK, nil, c.reply(q, e.b)
	case OpGetObjectPropDesc:
		b, code := propDesc(uint16(q.param(0)))
		return c.answer(q, b, code)
	case OpGetObjectPropValue:
		b, code := c.propValue(q.param(0), uint16(q.param(1)))
		return c.answer(q, b, code)
	case OpGetObjectPropList:
		b, code := c.propList(q)
		return c.answer(q, b, code)
	case OpSetObjectPropValue, OpSetObjectPropList:
		return c.setProps(q)
	case OpGetObjectReferences:
		if _, code := c.object(q.param(0)); code != OK {
			return code, nil, nil
		}
		return OK, nil, c.reply(q, make([]byte, 4))
	case OpSendPartialObject:
		return c.writePart(q)
	case OpTruncateObject:
		return c.edit(q.param(0), func(path string) error { return os.Truncate(path, offset(q)) }), nil, nil
	case OpBeginEditObject, OpEndEditObject:
		return c.edit(q.param(0), func(string) error { return nil }), nil, nil
	}
	return OperationNotSupported, nil, nil
}

func offset(q Request) int64 { return int64(uint64(q.param(2))<<32 | uint64(q.param(1))) }

func (c *Session) open(id uint32) {
	c.mu.Lock()
	c.id = id
	c.mu.Unlock()
}

func (c *Session) answer(q Request, b []byte, code uint16) (uint16, []uint32, error) {
	if code != OK {
		return code, nil, nil
	}
	return OK, nil, c.reply(q, b)
}

// refuse a request, after its data when it brings some.
func (c *Session) refuse(q Request, code uint16) (uint16, []uint32, error) {
	switch q.Op {
	case OpSendObjectInfo, OpSendObject, OpSetDevicePropValue, OpSetObjectPropValue, OpSetObjectPropList,
		OpSendObjectPropList, OpSendPartialObject:
		_, _, err := c.link.Receive(q, io.Discard, -1)
		return code, nil, err
	}
	return code, nil, nil
}

func (c *Session) object(h uint32) (*node, uint16) {
	c.tree.mu.Lock()
	defer c.tree.mu.Unlock()
	n := c.tree.nodes[h]
	if n == nil {
		return nil, InvalidObjectHandle
	}
	return n, OK
}

// file gives the path of a file, and if it may be changed.
func (c *Session) file(h uint32, change bool) (string, uint16) {
	c.tree.mu.Lock()
	defer c.tree.mu.Unlock()
	n := c.tree.nodes[h]
	if n == nil || n.dir {
		return "", InvalidObjectHandle
	}
	if change && n.store.ReadOnly {
		return "", StoreReadOnly
	}
	return n.path(), OK
}

// zeros after the end: a file that became shorter while we send it. The PC was promised a size.
type zeros struct {
	r     io.Reader
	short bool
}

func (z *zeros) Read(b []byte) (int, error) {
	if !z.short {
		if n, _ := z.r.Read(b); n > 0 {
			return n, nil
		}
		z.short = true
	}
	clear(b)
	return len(b), nil
}

func (c *Session) read(q Request, from int64, max uint32, whole bool) (uint16, []uint32, error) {
	path, rc := c.file(q.param(0), false)
	if rc != OK {
		return rc, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return code(err), nil, nil
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return code(err), nil, nil
	}
	size := i.Size() - from
	if from < 0 || size < 0 {
		return InvalidParameter, nil, nil
	}
	if !whole {
		// all: "until the end", but the response can only count to 4 GB
		size = min(size, int64(max))
	}
	z := &zeros{r: io.NewSectionReader(f, from, size)}
	if err := c.link.Send(q, z, size); err != nil {
		return 0, nil, err
	}
	if z.short {
		return IncompleteTransfer, nil, nil
	}
	if whole {
		return OK, nil, nil
	}
	return OK, []uint32{uint32(size)}, nil
}

// announce: a new object comes. Folders and empty files are made now, for the others the data comes next.
func (c *Session) announce(storage, parent uint32, format uint16, in incoming) (uint16, []uint32) {
	t := c.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	p, rc := t.folder(storage, parent)
	if rc != OK {
		return rc, nil
	}
	if !goodName(in.name) {
		return InvalidDataset, nil
	}
	if _, err := os.Lstat(filepath.Join(p.path(), in.name)); err == nil {
		return AccessDenied, nil // never write over something, the PC has to delete it first
	}
	if _, free, err := p.free(); err == nil && in.size > 0 && uint64(in.size) > free {
		return StoreFull, nil
	}
	in.parent = p
	var n *node
	var err error
	switch {
	case format == formatFolder:
		n, err = t.mkdir(p, in.name)
	case in.size == 0:
		path := filepath.Join(p.path(), in.name)
		var f *os.File
		if f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
			f.Close()
			if err = p.store.own(path, p.store.FileMode); err == nil {
				if !in.mtime.IsZero() {
					os.Chtimes(path, in.mtime, in.mtime)
				}
				n, err = t.enter(p, in.name)
			}
		}
		in.empty = n
		c.next = &in
	default:
		t.last++
		in.handle = t.last
		c.next = &in
	}
	if err != nil {
		c.next = nil
		return code(err), nil
	}
	if n != nil {
		in.handle = n.handle
		t.changed(c, EventObjectAdded, n.handle)
	}
	at := uint32(all)
	if p.handle != 0 {
		at = p.handle
	}
	return OK, []uint32{p.storeID, at, in.handle}
}

func (c *Session) sendObjectInfo(q Request) (uint16, []uint32, error) {
	d, err := c.dataset(q)
	if err != nil {
		return 0, nil, err
	}
	d.u32()
	format := d.u16()
	d.u16()
	size := int64(d.u32())
	if size == all {
		size = -1
	}
	d.take(2 + 4*3 + 4*3 + 4 + 2 + 4 + 4)
	in := incoming{name: d.str(), size: size}
	if d.err != nil {
		return InvalidDataset, nil, nil
	}
	d.str()
	if t, ok := parseDate(d.str()); ok && d.err == nil {
		in.mtime = t
	}
	rc, p := c.announce(q.param(0), q.param(1), format, in)
	return rc, p, nil
}

func (c *Session) sendObjectPropList(q Request) (uint16, []uint32, error) {
	d, err := c.dataset(q)
	if err != nil {
		return 0, nil, err
	}
	in := incoming{size: int64(uint64(q.param(3))<<32 | uint64(q.param(4)))}
	if in.size == all { // some programs say "more than 4 GB" the old way
		in.size = -1
	}
	for i := d.u32(); i > 0 && d.err == nil; i-- {
		d.u32()
		switch prop, typ := d.u16(), d.u16(); {
		case prop == propFileName && typ == typeStr:
			in.name = d.str()
		case prop == propDateModified && typ == typeStr:
			if t, ok := parseDate(d.str()); ok {
				in.mtime = t
			}
		default:
			d.skip(typ) // a title, an artist: that is in the file itself
		}
	}
	if d.err != nil || in.size < -1 {
		return InvalidDataset, nil, nil
	}
	rc, p := c.announce(q.param(0), q.param(1), uint16(q.param(2)), in)
	return rc, p, nil
}

// sendObject writes to a file with another name, it gets its own when it is complete.
func (c *Session) sendObject(q Request, in *incoming) (uint16, []uint32, error) {
	if in == nil {
		return c.refuse(q, NoValidObjectInfo)
	}
	if in.empty != nil {
		got, _, err := c.link.Receive(q, io.Discard, 0)
		c.next = nil
		if err == nil && got > 0 {
			return StoreFull, nil, nil // D.2.13: more than announced
		}
		return OK, nil, err
	}
	c.tree.mu.Lock()
	dir, own := in.parent.path(), in.parent.store
	c.tree.mu.Unlock()
	f, err := os.CreateTemp(dir, partial+"*")
	if err != nil {
		return c.refuse(q, code(err))
	}
	tmp := f.Name()
	done := false
	defer func() {
		if !done {
			f.Close()
			os.Remove(tmp)
		}
	}()
	k := &keep{w: f}
	got, promised, err := c.link.Receive(q, k, in.size)
	if err != nil {
		return 0, nil, err
	}
	switch {
	case k.err != nil:
		return code(k.err), nil, nil // c.next stays, the PC may try again
	case in.size >= 0 && got > in.size:
		return StoreFull, nil, nil
	case in.size >= 0 && got < in.size, promised >= 0 && got < promised:
		return IncompleteTransfer, nil, nil
	}
	if err = f.Close(); err == nil {
		err = own.own(tmp, own.FileMode)
	}
	if err == nil && !in.mtime.IsZero() {
		err = os.Chtimes(tmp, in.mtime, in.mtime)
	}
	if err != nil {
		return code(err), nil, nil
	}
	t := c.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if err = renameNew(tmp, filepath.Join(in.parent.path(), in.name)); err != nil {
		return code(err), nil, nil
	}
	done = true
	c.next = nil
	n, err := t.enter(in.parent, in.name)
	if err != nil {
		return code(err), nil, nil
	}
	// the number that the PC knows already
	delete(t.nodes, n.handle)
	n.handle = in.handle
	t.nodes[n.handle] = n
	t.changed(c, EventObjectAdded, n.handle)
	return OK, nil, nil
}

func (c *Session) delete(h uint32) uint16 {
	t := c.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if h == all {
		return ParameterNotSupported // everything on all storages in one go: no
	}
	n := t.nodes[h]
	if n == nil {
		return InvalidObjectHandle
	}
	if n.store.ReadOnly {
		return StoreReadOnly
	}
	rc := t.remove(n)
	if rc == OK {
		t.changed(c, EventObjectRemoved, h)
	}
	return rc
}

func (c *Session) relocate(q Request) (uint16, []uint32, error) {
	t := c.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.nodes[q.param(0)]
	if n == nil {
		return InvalidObjectHandle, nil, nil
	}
	p, rc := t.folder(q.param(1), q.param(2))
	if rc != OK {
		return rc, nil, nil
	}
	if q.Op == OpMoveObject {
		if n.store.ReadOnly {
			return StoreReadOnly, nil, nil
		}
		if err := t.rename(n, p, n.name); err != nil {
			return code(err), nil, nil
		}
		t.changed(c, EventObjectInfoChanged, n.handle)
		return OK, nil, nil
	}
	for a := p; a != nil; a = a.parent {
		if a == n {
			return InvalidParentObject, nil, nil
		}
	}
	if err := copyAll(n.path(), filepath.Join(p.path(), n.name), p.store); err != nil {
		return code(err), nil, nil
	}
	m, err := t.enter(p, n.name)
	if err != nil {
		return code(err), nil, nil
	}
	t.changed(c, EventObjectAdded, m.handle)
	return OK, []uint32{m.handle}, nil
}

// edit changes a file in place and looks at its size again.
func (c *Session) edit(h uint32, f func(path string) error) uint16 {
	path, rc := c.file(h, true)
	if rc != OK {
		return rc
	}
	if err := f(path); err != nil {
		return code(err)
	}
	t := c.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := t.nodes[h]; n != nil {
		if i, err := os.Lstat(n.path()); err == nil {
			if _, _, fresh := t.add(n.parent, i); fresh {
				t.changed(c, EventObjectInfoChanged, h)
			}
		}
	}
	return OK
}

func (c *Session) writePart(q Request) (uint16, []uint32, error) {
	path, rc := c.file(q.param(0), true)
	if rc != OK {
		return c.refuse(q, rc)
	}
	at := offset(q)
	if at < 0 {
		return c.refuse(q, InvalidParameter)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return c.refuse(q, code(err))
	}
	defer f.Close()
	k := &keep{w: io.NewOffsetWriter(f, at)}
	got, _, err := c.link.Receive(q, k, int64(q.param(3)))
	if err != nil {
		return 0, nil, err
	}
	if k.err != nil {
		return code(k.err), nil, nil
	}
	return c.edit(q.param(0), func(string) error { return nil }), []uint32{uint32(got)}, nil
}

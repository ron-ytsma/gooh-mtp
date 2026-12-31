package ptpip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/ron-ytsma/gooh-mtp/mtp"
)

// A small PC, to test the whole way: TCP, the requests and the files on disk.
type pc struct {
	t     *testing.T
	c, ev net.Conn
	id    uint32
}

var le = binary.LittleEndian

func (p *pc) read(c net.Conn) (uint32, []byte) {
	p.t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	h := make([]byte, 8)
	if _, err := io.ReadFull(c, h); err != nil {
		p.t.Fatal(err)
	}
	b := make([]byte, le.Uint32(h)-8)
	if _, err := io.ReadFull(c, b); err != nil {
		p.t.Fatal(err)
	}
	return le.Uint32(h[4:]), b
}

func (p *pc) ask(op uint16, params ...uint32) {
	p.id++
	b := le.AppendUint32(nil, 1)
	b = append(b, message(op, p.id, params)...)
	p.c.Write(append(packet(request, len(b)), b...))
}

// answer reads until the response.
func (p *pc) answer() (code uint16, params []uint32, in []byte) {
	p.t.Helper()
	for {
		switch kind, b := p.read(p.c); kind {
		case response:
			for a := b[6:]; len(a) >= 4; a = a[4:] {
				params = append(params, le.Uint32(a))
			}
			return le.Uint16(b), params, in
		case data, endData:
			in = append(in, b[4:]...)
		}
	}
}

func (p *pc) do(want uint16, op uint16, params ...uint32) ([]uint32, []byte) {
	p.t.Helper()
	p.ask(op, params...)
	code, out, in := p.answer()
	if code != want {
		p.t.Fatalf("%#x %x gives %#x, not %#x", op, params, code, want)
	}
	return out, in
}

func (p *pc) give(want uint16, out []byte, op uint16, params ...uint32) []uint32 {
	p.t.Helper()
	p.ask(op, params...)
	id := le.AppendUint32(nil, p.id)
	p.c.Write(append(append(packet(startData, 12), id...), le.AppendUint64(nil, uint64(len(out)))...))
	half := len(out) / 2
	p.c.Write(append(append(packet(data, 4+half), id...), out[:half]...))
	p.c.Write(append(append(packet(endData, 4+len(out)-half), id...), out[half:]...))
	code, got, _ := p.answer()
	if code != want {
		p.t.Fatalf("%#x %x gives %#x, not %#x", op, params, code, want)
	}
	return got
}

func text(s string) []byte {
	if s == "" {
		return []byte{0}
	}
	u := append(utf16.Encode([]rune(s)), 0)
	b := []byte{byte(len(u))}
	for _, c := range u {
		b = le.AppendUint16(b, c)
	}
	return b
}

func info(name string, format uint16, size uint32) []byte {
	b := make([]byte, 52)
	le.PutUint16(b[4:], format)
	le.PutUint32(b[8:], size)
	b = append(b, text(name)...)
	b = append(b, 0)
	b = append(b, text("20240229T123456Z")...)
	return append(b, 0)
}

func (p *pc) event(want uint16) uint32 {
	p.t.Helper()
	kind, b := p.read(p.ev)
	if kind != event || le.Uint16(b) != want {
		p.t.Fatalf("event %#x, not %#x", le.Uint16(b), want)
	}
	return le.Uint32(b[6:])
}

func (p *pc) quiet() {
	p.t.Helper()
	p.ev.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	b := make([]byte, 64)
	if n, _ := p.ev.Read(b); n > 0 {
		p.t.Fatalf("event that should not be: % x", b[:n])
	}
}

func start(t *testing.T, s ...mtp.Storage) (dial func() *pc) {
	return startWith(t, nil, s...)
}

func startWith(t *testing.T, changed func(), s ...mtp.Storage) (dial func() *pc) {
	server, err := mtp.NewServer(mtp.Device{Name: "test"}, s)
	if err != nil {
		t.Fatal(err)
	}
	server.Changed = changed
	n, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	go (&Listener{Name: "test"}).Run(n, server)
	return func() *pc {
		p := &pc{t: t}
		p.c, _ = net.Dial("tcp", n.Addr().String())
		hello := append(make([]byte, 16), 'x', 0, 0, 0, 0, 0, 1, 0)
		p.c.Write(append(packet(initCommand, len(hello)), hello...))
		kind, b := p.read(p.c)
		if kind != initCommandAck {
			t.Fatal("no hello back")
		}
		p.ev, _ = net.Dial("tcp", n.Addr().String())
		p.ev.Write(append(packet(initEvent, 4), b[:4]...))
		if kind, _ = p.read(p.ev); kind != initEventAck {
			t.Fatal("no events")
		}
		t.Cleanup(func() { p.c.Close(); p.ev.Close() })
		p.do(mtp.OK, mtp.OpOpenSession, 1)
		return p
	}
}

func list(b []byte) (out []uint32) {
	for b = b[4:]; len(b) >= 4; b = b[4:] {
		out = append(out, le.Uint32(b))
	}
	return
}

const root = 0xFFFFFFFF

func disk(t *testing.T) (string, mtp.Storage) {
	d := t.TempDir()
	return d, mtp.Storage{Name: "disk", Path: d, UID: -1, GID: -1, FileMode: 0o640, DirMode: 0o750}
}

func TestFiles(t *testing.T) {
	d, s := disk(t)
	os.WriteFile(d+"/old.txt", []byte("hello"), 0o644)
	os.WriteFile(d+"/.secret", nil, 0o644)
	os.Symlink("/etc/passwd", d+"/link")
	p := start(t, s)()
	_, b := p.do(mtp.OK, mtp.OpGetStorageIDs)
	store := list(b)[0]
	_, b = p.do(mtp.OK, mtp.OpGetObjectHandles, store, 0, root)
	h := list(b)
	if len(h) != 1 {
		t.Fatalf("%d objects, only old.txt should be seen", len(h))
	}
	if _, b = p.do(mtp.OK, mtp.OpGetObject, h[0]); string(b) != "hello" {
		t.Fatalf("%q", b)
	}
	if n, b := p.do(mtp.OK, mtp.OpGetPartialObject, h[0], 1, 3); string(b) != "ell" || n[0] != 3 {
		t.Fatalf("%q %v", b, n)
	}
	p.do(mtp.InvalidParameter, mtp.OpGetPartialObject, h[0], 6, 3)

	// a folder with a file in it, there and back
	dir := p.give(mtp.OK, info("Müziek ♪", 0x3001, 0), mtp.OpSendObjectInfo, store, root)[2]
	big := make([]byte, 3<<20+77)
	rand.New(rand.NewSource(1)).Read(big)
	f := p.give(mtp.OK, info("a.flac", 0xB906, uint32(len(big))), mtp.OpSendObjectInfo, store, dir)[2]
	p.give(mtp.OK, big, mtp.OpSendObject)
	i, err := os.Stat(d + "/Müziek ♪/a.flac")
	if err != nil {
		t.Fatal(err)
	}
	if i.Mode() != 0o640 || i.ModTime().UTC().Format(time.DateTime) != "2024-02-29 12:34:56" {
		t.Fatal(i.Mode(), i.ModTime())
	}
	if _, b = p.do(mtp.OK, mtp.OpGetObject, f); !bytes.Equal(b, big) {
		t.Fatal("the file came back different")
	}
	// what the PC did itself is not told to it
	p.quiet()

	// change in place
	p.give(mtp.OK, []byte("XY"), mtp.OpSendPartialObject, h[0], 4, 0, 2)
	p.do(mtp.OK, mtp.OpTruncateObject, h[0], 5, 0)
	if b, _ := os.ReadFile(d + "/old.txt"); string(b) != "hellX" {
		t.Fatalf("%q", b)
	}
	// name, move, copy, delete
	p.give(mtp.OK, text("new.txt"), mtp.OpSetObjectPropValue, h[0], 0xDC07)
	p.do(mtp.OK, mtp.OpMoveObject, h[0], store, dir)
	p.do(mtp.AccessDenied, mtp.OpMoveObject, dir, store, dir)
	p.do(mtp.AccessDenied, mtp.OpCopyObject, dir, store, 0) // the name is there already
	other := p.give(mtp.OK, info("other", 0x3001, 0), mtp.OpSendObjectInfo, store, root)[2]
	c, _ := p.do(mtp.OK, mtp.OpCopyObject, dir, store, other)
	if b, _ := os.ReadFile(d + "/other/Müziek ♪/new.txt"); string(b) != "hellX" {
		t.Fatalf("%q", b)
	}
	p.do(mtp.OK, mtp.OpDeleteObject, dir)
	if _, err := os.Stat(d + "/Müziek ♪"); err == nil {
		t.Fatal("still there")
	}
	p.do(mtp.InvalidObjectHandle, mtp.OpGetObject, f)
	_, b = p.do(mtp.OK, mtp.OpGetObjectPropList, c[0], 0, 0xDC07, 0, 1)
	if le.Uint32(b) != 3 {
		t.Fatalf("%d names, not of the folder and its two files", le.Uint32(b))
	}
}

func TestGuards(t *testing.T) {
	d, s := disk(t)
	os.WriteFile(d+"/keep.txt", []byte("keep"), 0o644)
	ro := s
	ro.Name, ro.Path, ro.ReadOnly = "ro", t.TempDir(), true
	os.WriteFile(ro.Path+"/x", []byte("x"), 0o644)
	p := start(t, s, ro)()
	_, b := p.do(mtp.OK, mtp.OpGetStorageIDs)
	ids := list(b)
	for _, name := range []string{"../out", "a/b", "..", ".", "", "a\x00b"} {
		if name == "a\x00b" {
			continue // the text ends there
		}
		p.give(mtp.InvalidDataset, info(name, 0x3000, 1), mtp.OpSendObjectInfo, ids[0], root)
	}
	p.give(mtp.AccessDenied, info("keep.txt", 0x3000, 1), mtp.OpSendObjectInfo, ids[0], root)
	p.give(mtp.StoreReadOnly, info("y", 0x3000, 1), mtp.OpSendObjectInfo, ids[1], root)
	p.give(mtp.InvalidDataset, []byte{1, 2, 3}, mtp.OpSendObjectInfo, ids[0], root)
	p.give(mtp.NoValidObjectInfo, []byte("data"), mtp.OpSendObject)
	p.give(mtp.InvalidDataset, []byte{255, 255, 255, 255, 0, 0, 0, 0, 7, 0xDC, 1, 0x40, 255, 255, 255, 255}, mtp.OpSendObjectPropList, ids[0], root, 0x3000, 0, 1)
	_, b = p.do(mtp.OK, mtp.OpGetObjectHandles, ids[1], 0, root)
	x := list(b)[0]
	p.do(mtp.StoreReadOnly, mtp.OpDeleteObject, x)
	p.do(mtp.StoreReadOnly, mtp.OpTruncateObject, x, 0, 0)
	p.do(mtp.StoreReadOnly, mtp.OpMoveObject, x, ids[0], 0)
	p.do(mtp.ParameterNotSupported, mtp.OpDeleteObject, root)
	p.do(mtp.InvalidObjectHandle, mtp.OpGetObject, 9999)
	p.do(mtp.OperationNotSupported, 0x100F, ids[0]) // format the disk: no
	// too much and too little data: nothing stays behind
	p.give(mtp.OK, info("z", 0x3000, 5), mtp.OpSendObjectInfo, ids[0], root)
	p.give(mtp.IncompleteTransfer, []byte("1234"), mtp.OpSendObject)
	p.give(mtp.StoreFull, []byte("123456"), mtp.OpSendObject)
	if l, _ := os.ReadDir(d); len(l) != 1 {
		t.Fatal(l)
	}
	p.give(mtp.OK, []byte("12345"), mtp.OpSendObject) // it may try again
	p.do(mtp.OK, mtp.OpCloseSession)
	p.do(mtp.SessionNotOpen, mtp.OpGetStorageIDs)
}

func TestEvents(t *testing.T) {
	d, s := disk(t)
	os.Mkdir(d+"/sub", 0o755)
	var changes atomic.Int32
	dial := startWith(t, func() { changes.Add(1) }, s)
	p := dial()
	_, b := p.do(mtp.OK, mtp.OpGetObjectHandles, root, 0, root)
	sub := list(b)[0]
	os.WriteFile(d+"/a", []byte("1"), 0o644)
	a := p.event(mtp.EventObjectAdded)
	os.WriteFile(d+"/a", []byte("22"), 0o644)
	if p.event(mtp.EventObjectInfoChanged) != a {
		t.Fatal("another object")
	}
	os.WriteFile(d+"/sub/b", nil, 0o644) // never looked in there
	p.quiet()
	os.Rename(d+"/a", d+"/c")
	if p.event(mtp.EventObjectRemoved) != a {
		t.Fatal("another object")
	}
	p.event(mtp.EventObjectAdded)
	if changes.Load() != 0 {
		t.Fatal("that was not the PC")
	}
	// a second PC is told what the first one does
	q := dial()
	p.do(mtp.OK, mtp.OpDeleteObject, sub)
	if q.event(mtp.EventObjectRemoved) != sub {
		t.Fatal("another object")
	}
	p.quiet()
	if changes.Load() != 1 {
		t.Fatal(changes.Load(), "changes by the PC, not 1")
	}
}

func TestCancel(t *testing.T) {
	d, s := disk(t)
	f, _ := os.Create(d + "/big")
	f.Truncate(1 << 30)
	f.Close()
	p := start(t, s)()
	_, b := p.do(mtp.OK, mtp.OpGetObjectHandles, root, 0, root)
	begin := time.Now()
	p.ask(mtp.OpGetObject, list(b)[0])
	p.read(p.c)
	p.c.Write(append(packet(cancel, 4), le.AppendUint32(nil, p.id)...))
	code, _, in := p.answer()
	if code != 0x201F || len(in) > 200<<20 {
		t.Fatalf("%#x after %d bytes, %v", code, len(in), time.Since(begin))
	}
	// and in the other direction
	ids := func() uint32 { _, b := p.do(mtp.OK, mtp.OpGetStorageIDs); return list(b)[0] }()
	p.give(mtp.OK, info("half", 0x3000, 100), mtp.OpSendObjectInfo, ids, root)
	p.ask(mtp.OpSendObject)
	id := le.AppendUint32(nil, p.id)
	p.c.Write(append(append(packet(startData, 12), id...), le.AppendUint64(nil, 100)...))
	p.c.Write(append(append(packet(data, 7), id...), 1, 2, 3))
	p.c.Write(append(packet(cancel, 4), id...))
	if code, _, _ := p.answer(); code != 0x201F {
		t.Fatalf("%#x", code)
	}
	if l, _ := filepath.Glob(d + "/.*"); len(l) != 0 {
		t.Fatal(l)
	}
	p.do(mtp.OK, mtp.OpGetStorageIDs)
}

func TestNonsense(t *testing.T) {
	d, s := disk(t)
	_ = d
	dial := start(t, s)
	addr := dial().c.RemoteAddr().String()
	for _, b := range [][]byte{
		{0, 0, 0, 0, 1, 0, 0, 0}, {255, 255, 255, 255, 1, 0, 0, 0}, {8, 0, 0, 0, 1, 0, 0, 0}, {8, 0, 0, 0, 3, 0, 0, 0}, []byte("GET / HTTP/1.1\r\n\r\n"),
	} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		c.Write(b)
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if n, err := c.Read(make([]byte, 100)); err != io.EOF && !errors.Is(err, syscall.ECONNRESET) {
			t.Errorf("% x: %d bytes, %v", b, n, err)
		}
		c.Close()
	}
	dial().do(mtp.OK, mtp.OpGetStorageIDs) // still there for others
}

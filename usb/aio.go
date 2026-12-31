package usb

import (
	"sync"
	"syscall"
	"unsafe"
)

// Linux asynchronous I/O (io_submit). A normal read or write on an endpoint cannot be stopped without losing count
// of what went over the cable, this can. It also keeps several blocks in flight, which USB 3 needs for its speed.

type iocb struct {
	data     uint64
	key      uint32 // little endian machines: key first, then the flags
	rwFlags  uint32
	op       uint16
	prio     int16
	fd       uint32
	buf      uint64
	size     uint64
	offset   int64
	reserved uint64
	flags    uint32
	resfd    uint32
}

type ioEvent struct {
	data uint64
	obj  uint64
	res  int64
	res2 int64
}

type aio struct {
	ctx uintptr
	mu  sync.Mutex
	ops map[uint64]*op
	n   uint64
}

// op is one block on its way. buf is outside of the Go heap, the kernel writes in it.
type op struct {
	cb   *iocb
	mem  []byte
	buf  []byte
	done chan struct{}
	busy bool
	n    int
	err  error
}

func newAIO() (*aio, error) {
	a := &aio{ops: map[uint64]*op{}}
	if _, _, e := syscall.Syscall(syscall.SYS_IO_SETUP, 64, uintptr(unsafe.Pointer(&a.ctx)), 0); e != 0 {
		return nil, e
	}
	go a.collect()
	return a, nil
}

// newOp makes a block of a size. The control block is in the same memory, so nothing of it moves.
func (a *aio) newOp(size int) (*op, error) {
	mem, err := syscall.Mmap(-1, 0, 4096+size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return nil, err
	}
	return &op{cb: (*iocb)(unsafe.Pointer(&mem[0])), mem: mem, buf: mem[4096:]}, nil
}

const (
	opRead  = 0
	opWrite = 1
)

func (a *aio) submit(o *op, fd int, kind uint16, size int) error {
	a.mu.Lock()
	a.n++
	id := a.n
	a.ops[id] = o
	a.mu.Unlock()
	o.done, o.busy = make(chan struct{}), true
	*o.cb = iocb{data: id, op: kind, fd: uint32(fd), buf: uint64(uintptr(unsafe.Pointer(&o.mem[4096-1])) + 1), size: uint64(size)}
	for {
		_, _, e := syscall.Syscall(syscall.SYS_IO_SUBMIT, a.ctx, 1, uintptr(unsafe.Pointer(&o.cb)))
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			a.mu.Lock()
			delete(a.ops, id)
			a.mu.Unlock()
			o.busy = false
			return e
		}
		return nil
	}
}

func (a *aio) cancel(o *op) {
	if o.busy {
		var ev ioEvent
		// the result comes with collect, also of what is cancelled
		syscall.Syscall(syscall.SYS_IO_CANCEL, a.ctx, uintptr(unsafe.Pointer(o.cb)), uintptr(unsafe.Pointer(&ev)))
	}
}

func (a *aio) collect() {
	ev := make([]ioEvent, 32)
	for {
		n, _, e := syscall.Syscall6(syscall.SYS_IO_GETEVENTS, a.ctx, 1, uintptr(len(ev)), uintptr(unsafe.Pointer(&ev[0])), 0, 0)
		if e == syscall.EINTR {
			continue
		}
		if e != 0 {
			return
		}
		a.mu.Lock()
		for _, v := range ev[:n] {
			o := a.ops[v.data]
			if o == nil {
				continue
			}
			delete(a.ops, v.data)
			o.n, o.err = int(v.res), nil
			if v.res < 0 {
				o.n, o.err = 0, syscall.Errno(-v.res)
			}
			close(o.done)
		}
		a.mu.Unlock()
	}
}

package mtp

import (
	"encoding/binary"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The watcher tells the PC about changes made on the board. It looks (inotify) at the folders that a PC has read,
// of others the PC knows nothing.
type watcher struct {
	fd     int
	byID   map[int32]*node
	byNode map[*node]int32
	warned bool
}

const watched = syscall.IN_CREATE | syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO |
	syscall.IN_DELETE | syscall.IN_ONLYDIR | syscall.IN_DONT_FOLLOW | syscall.IN_EXCL_UNLINK

func (t *tree) startWatch() error {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC)
	if err != nil {
		return err
	}
	t.watch = &watcher{fd: fd, byID: map[int32]*node{}, byNode: map[*node]int32{}}
	go t.watchLoop()
	return nil
}

func (w *watcher) add(n *node) {
	if w == nil || w.byNode[n] != 0 {
		return
	}
	id, err := syscall.InotifyAddWatch(w.fd, n.path(), watched)
	if err != nil {
		if !w.warned {
			log.Printf("changes in %s are not reported to the PC: %v", n.path(), err)
			w.warned = true
		}
		return
	}
	w.byID[int32(id)], w.byNode[n] = n, int32(id)
}

func (w *watcher) remove(n *node) {
	if w == nil || w.byNode[n] == 0 {
		return
	}
	id := w.byNode[n]
	delete(w.byNode, n)
	if w.byID[id] == n {
		delete(w.byID, id)
		syscall.InotifyRmWatch(w.fd, uint32(id))
	}
}

func (t *tree) watchLoop() {
	buf := make([]byte, 64<<10)
	for {
		n, err := syscall.Read(t.watch.fd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			return
		}
		t.mu.Lock()
		for b := buf[:n]; len(b) >= syscall.SizeofInotifyEvent; {
			id, mask, size := int32(binary.NativeEndian.Uint32(b)), binary.NativeEndian.Uint32(b[4:]), int(binary.NativeEndian.Uint32(b[12:]))
			name := strings.TrimRight(string(b[syscall.SizeofInotifyEvent:][:size]), "\x00")
			b = b[syscall.SizeofInotifyEvent+size:]
			t.seen(id, mask, name)
		}
		t.mu.Unlock()
	}
}

// seen compares the disk with the tree. What a PC did itself is in the tree already, so that gives no event.
func (t *tree) seen(id int32, mask uint32, name string) {
	if mask&syscall.IN_Q_OVERFLOW != 0 {
		log.Print("too many changes at once, the PC may show an old list")
		return
	}
	p := t.watch.byID[id]
	if p == nil {
		return
	}
	if mask&syscall.IN_IGNORED != 0 {
		delete(t.watch.byID, id)
		delete(t.watch.byNode, p)
		return
	}
	if name == "" || strings.HasPrefix(name, partial) || p.children == nil {
		return
	}
	i, err := os.Lstat(filepath.Join(p.path(), name))
	if err != nil || !p.visible(i) {
		if n := p.children[name]; n != nil {
			t.forget(n)
			t.changed(nil, EventObjectRemoved, n.handle)
		}
		return
	}
	// a new file is reported when it is written, not when it is still empty
	if p.children[name] == nil && !i.IsDir() && mask&syscall.IN_CREATE != 0 {
		return
	}
	n, isNew, fresh := t.add(p, i)
	if isNew {
		t.changed(nil, EventObjectAdded, n.handle)
	} else if fresh && !n.dir {
		t.changed(nil, EventObjectInfoChanged, n.handle)
	}
}

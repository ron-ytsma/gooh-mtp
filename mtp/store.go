package mtp

import (
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
)

// Storage is a folder that the PC sees as a disk.
type Storage struct {
	Name     string
	Path     string
	ReadOnly bool
	Hidden   bool // show names that start with a dot
	UID, GID int  // owner of new files, -1: leave it
	FileMode fs.FileMode
	DirMode  fs.FileMode
}

// The tree holds what a PC asked for, not the whole disk: a folder is read when somebody opens it.
// MTP knows objects by number (handle), a number stays with its file as long as the program runs.
type tree struct {
	mu      sync.Mutex
	stores  []*node // roots, the storage id is the index
	nodes   map[uint32]*node
	last    uint32
	watch   *watcher
	changed func(from *Session, event uint16, handle uint32)
}

type node struct {
	handle   uint32 // 0: the root of a storage
	parent   *node
	name     string
	dir      bool
	size     int64
	mtime    time.Time
	children map[string]*node // nil: not read yet
	store    *Storage
	storeID  uint32
}

const partial = ".gooh-mtp-" // a file that is still on its way in

func newTree(storages []Storage) *tree {
	t := &tree{nodes: map[uint32]*node{}, changed: func(*Session, uint16, uint32) {}}
	for i := range storages {
		// 5.2.1: high half the disk, low half the partition, both not 0
		t.stores = append(t.stores, &node{dir: true, store: &storages[i], storeID: uint32(i+1)<<16 | 1})
	}
	return t
}

func (n *node) path() string {
	if n.parent == nil {
		return n.store.Path
	}
	return filepath.Join(n.parent.path(), n.name)
}

func (n *node) parentHandle() uint32 {
	if n.parent == nil {
		return 0
	}
	return n.parent.handle
}

func (n *node) format() uint16 {
	if n.dir {
		return formatFolder
	}
	if f, ok := formats[strings.ToLower(filepath.Ext(n.name))]; ok {
		return f
	}
	return formatUndefined
}

// uid is the same after a restart, as long as the file is in the same place.
func (n *node) uid() []byte {
	h := fnv.New128a()
	io.WriteString(h, n.store.Name+"\x00"+n.path())
	return h.Sum(nil)
}

func (n *node) free() (total, free uint64, err error) {
	var s syscall.Statfs_t
	if err = syscall.Statfs(n.store.Path, &s); err != nil {
		return
	}
	return s.Blocks * uint64(s.Bsize), s.Bavail * uint64(s.Bsize), nil
}

// present: a disk that is not there (yet) is no storage.
func (n *node) present() bool {
	i, err := os.Stat(n.store.Path)
	return err == nil && i.IsDir()
}

func (t *tree) store(id uint32) *node {
	for _, s := range t.stores {
		if s.storeID == id && s.present() {
			return s
		}
	}
	return nil
}

// add puts a file in the tree, or renews what is known of it. fresh: it was not there, or is other than before.
func (t *tree) add(p *node, i fs.FileInfo) (n *node, isNew, fresh bool) {
	n = p.children[i.Name()]
	if n != nil && n.dir != i.IsDir() {
		t.forget(n)
		n = nil
	}
	if n == nil {
		t.last++
		n = &node{handle: t.last, parent: p, name: i.Name(), dir: i.IsDir(), store: p.store, storeID: p.storeID}
		t.nodes[n.handle] = n
		if p.children != nil {
			p.children[n.name] = n
		}
		isNew = true
	}
	size := i.Size()
	if n.dir {
		size = 0
	}
	fresh = isNew || n.size != size || !n.mtime.Equal(i.ModTime())
	n.size, n.mtime = size, i.ModTime()
	return
}

func (t *tree) forget(n *node) {
	for _, c := range n.children {
		t.forget(c)
	}
	if n.dir {
		t.watch.remove(n)
	}
	delete(t.nodes, n.handle)
	if n.parent != nil && n.parent.children[n.name] == n {
		delete(n.parent.children, n.name)
	}
}

// visible: only files and folders. A link could point outside of the storage, so those are not shown.
func (n *node) visible(i fs.FileInfo) bool {
	if !i.Mode().IsRegular() && !i.IsDir() {
		return false
	}
	return n.store.Hidden || !strings.HasPrefix(i.Name(), ".")
}

// list reads a folder and gives what is in it, by name.
func (t *tree) list(p *node) ([]*node, error) {
	t.watch.add(p) // before reading, so nothing is missed in between
	entries, err := os.ReadDir(p.path())
	if err != nil {
		return nil, err
	}
	if p.children == nil {
		p.children = make(map[string]*node, len(entries))
	}
	seen := make(map[string]bool, len(entries))
	var out []*node
	for _, e := range entries {
		i, err := e.Info()
		if err != nil || !p.visible(i) || len(utf16.Encode([]rune(i.Name()))) > 254 {
			continue
		}
		n, _, _ := t.add(p, i)
		seen[n.name] = true
		out = append(out, n)
	}
	for name, n := range p.children {
		if !seen[name] {
			t.forget(n)
		}
	}
	return out, nil
}

// walk lists down to a depth, depth < 0: everything.
func (t *tree) walk(p *node, depth int, f func(*node)) {
	if depth == 0 || !p.dir {
		return
	}
	children, _ := t.list(p) // a folder we may not read is empty
	for _, c := range children {
		f(c)
		t.walk(c, depth-1, f)
	}
}

// find gives the objects of 'storage, format, parent' of GetObjectHandles.
func (t *tree) find(storage, format, parent uint32) ([]uint32, uint16) {
	roots := t.stores
	if storage != all {
		s := t.store(storage)
		if s == nil {
			return nil, InvalidStorageID
		}
		roots = []*node{s}
	}
	depth := -1
	switch parent {
	case 0:
	case all:
		depth = 1
	default:
		p := t.nodes[parent]
		if p == nil {
			return nil, InvalidObjectHandle
		}
		if !p.dir {
			return nil, InvalidParentObject
		}
		roots, depth = []*node{p}, 1
	}
	out := []uint32{}
	for _, r := range roots {
		t.walk(r, depth, func(n *node) {
			if format == 0 || uint32(n.format()) == format {
				out = append(out, n.handle)
			}
		})
	}
	return out, OK
}

// folder is the place for a new object. Storage 0: we choose, parent 0 or all: the root.
func (t *tree) folder(storage, parent uint32) (*node, uint16) {
	var p *node
	if parent != 0 && parent != all {
		if p = t.nodes[parent]; p == nil {
			return nil, InvalidObjectHandle
		}
		if !p.dir {
			return nil, InvalidParentObject
		}
	} else if storage == 0 || storage == all {
		for _, s := range t.stores {
			if s.present() && !s.store.ReadOnly {
				p = s
				break
			}
		}
		if p == nil {
			return nil, StoreNotAvailable
		}
	} else if p = t.store(storage); p == nil {
		return nil, InvalidStorageID
	}
	if p.store.ReadOnly {
		return nil, StoreReadOnly
	}
	if p.children == nil {
		if _, err := t.list(p); err != nil {
			return nil, code(err)
		}
	}
	return p, OK
}

// goodName: a name comes from outside and must stay one name in one folder.
func goodName(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 255 && !strings.ContainsAny(s, "/\x00") && !strings.HasPrefix(s, partial)
}

// code turns an error of the disk into a response.
func code(err error) uint16 {
	switch {
	case err == nil:
		return OK
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return StoreFull
	case errors.Is(err, syscall.EROFS):
		return StoreReadOnly
	case errors.Is(err, fs.ErrNotExist):
		return InvalidObjectHandle
	case errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrExist), errors.Is(err, syscall.ENOTEMPTY):
		return AccessDenied
	}
	return GeneralError
}

// own gives a new file or folder its owner and mode.
func (s *Storage) own(path string, mode fs.FileMode) error {
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	if s.UID >= 0 || s.GID >= 0 {
		return os.Lchown(path, s.UID, s.GID)
	}
	return nil
}

// enter takes a new file on disk into the tree.
func (t *tree) enter(p *node, name string) (*node, error) {
	i, err := os.Lstat(filepath.Join(p.path(), name))
	if err != nil {
		return nil, err
	}
	n, _, _ := t.add(p, i)
	return n, nil
}

func (t *tree) mkdir(p *node, name string) (*node, error) {
	path := filepath.Join(p.path(), name)
	if err := os.Mkdir(path, p.store.DirMode); err != nil {
		return nil, err
	}
	if err := p.store.own(path, p.store.DirMode); err != nil {
		return nil, err
	}
	return t.enter(p, name)
}

func (t *tree) rename(n *node, p *node, name string) error {
	from, to := n.path(), filepath.Join(p.path(), name)
	if from == to {
		return nil
	}
	for q := p; q != nil; q = q.parent {
		if q == n {
			return fs.ErrPermission // into itself
		}
	}
	if err := move(from, to); err != nil {
		return err
	}
	t.unwatch(n) // the watcher knows folders by their path
	if n.parent.children[n.name] == n {
		delete(n.parent.children, n.name)
	}
	n.parent, n.name = p, name
	t.adopt(n, p)
	if old := p.children[name]; old != nil && old != n {
		t.forget(old)
	}
	p.children[name] = n
	return nil
}

// adopt: a move to another storage counts for all that is in it.
func (t *tree) adopt(n, p *node) {
	n.store, n.storeID = p.store, p.storeID
	for _, c := range n.children {
		t.adopt(c, p)
	}
}

func (t *tree) unwatch(n *node) {
	if n.dir {
		t.watch.remove(n)
	}
	for _, c := range n.children {
		t.unwatch(c)
	}
}

// move never replaces something. Within a disk it is a rename, to another disk a copy and then a delete.
func move(from, to string) error {
	err := renameNew(from, to)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err = copyAll(from, to, nil); err != nil {
		return err
	}
	return os.RemoveAll(from)
}

// renameNew fails when there is something with that name already.
func renameNew(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return &fs.PathError{Op: "rename", Path: to, Err: fs.ErrExist}
	}
	return os.Rename(from, to)
}

// copyAll copies a file or folder to a name that is new. What is half done when it fails is taken away.
func copyAll(from, to string, own *Storage) (err error) {
	i, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(to); err == nil {
		return &fs.PathError{Op: "copy", Path: to, Err: fs.ErrExist}
	}
	defer func() {
		if err != nil {
			os.RemoveAll(to)
		}
	}()
	return copyInto(from, to, i, own)
}

func copyInto(from, to string, i fs.FileInfo, own *Storage) error {
	finish := func() error {
		if own == nil { // a move keeps the owner
			s := i.Sys().(*syscall.Stat_t)
			if err := os.Lchown(to, int(s.Uid), int(s.Gid)); err != nil && os.Geteuid() == 0 {
				return err
			}
			os.Chmod(to, i.Mode().Perm())
		} else {
			mode := own.FileMode
			if i.IsDir() {
				mode = own.DirMode
			}
			if err := own.own(to, mode); err != nil {
				return err
			}
		}
		return os.Chtimes(to, i.ModTime(), i.ModTime())
	}
	if i.IsDir() {
		if err := os.Mkdir(to, 0o700); err != nil {
			return err
		}
		entries, err := os.ReadDir(from)
		if err != nil {
			return err
		}
		for _, e := range entries {
			c, err := e.Info()
			if err != nil {
				return err
			}
			if err = copyInto(filepath.Join(from, e.Name()), filepath.Join(to, e.Name()), c, own); err != nil {
				return err
			}
		}
		return finish()
	}
	if i.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(from)
		if err != nil {
			return err
		}
		return os.Symlink(target, to)
	}
	if !i.Mode().IsRegular() {
		return &fs.PathError{Op: "copy", Path: from, Err: fs.ErrPermission}
	}
	r, err := os.Open(from)
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = io.Copy(w, r); err != nil {
		w.Close()
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	return finish()
}

// remove deletes an object and what is in it.
func (t *tree) remove(n *node) uint16 {
	path := n.path()
	before := 0
	if n.dir {
		filepath.WalkDir(path, func(string, fs.DirEntry, error) error { before++; return nil })
	}
	if err := os.RemoveAll(path); err != nil {
		left := 0
		filepath.WalkDir(path, func(string, fs.DirEntry, error) error { left++; return nil })
		if n.dir {
			t.refresh(n)
		}
		if left < before {
			return PartialDeletion
		}
		return code(err)
	}
	t.forget(n)
	return OK
}

// refresh reads folders again that were read before.
func (t *tree) refresh(n *node) {
	if n.children == nil {
		return
	}
	t.list(n)
	var dirs []*node
	for _, c := range n.children {
		if c.dir {
			dirs = append(dirs, c)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].handle < dirs[j].handle })
	for _, d := range dirs {
		t.refresh(d)
	}
}

func chtimes(path string, t time.Time) error { return os.Chtimes(path, t, t) }

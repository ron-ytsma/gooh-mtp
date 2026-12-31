package mtp

import (
	"sort"
)

// The datasets that describe the device, a storage and an object.

func (s *Server) deviceInfo() []byte {
	var e encoder
	e.u16(100) // PTP 1.00
	e.u32(6)   // Microsoft: the number that MTP devices use in practice, the text says 0xFFFFFFFF
	e.u16(100)
	e.str("microsoft.com: 1.0; android.com: 1.0;")
	e.u16(0)
	e.codes(operations)
	e.codes([]uint16{EventObjectAdded, EventObjectRemoved, EventObjectInfoChanged})
	e.codes([]uint16{devSyncPartner, devFriendlyName})
	e.codes(nil)
	e.codes(playable())
	e.str(s.dev.Manufacturer)
	e.str(s.dev.Model)
	e.str(s.dev.Version)
	e.str(s.dev.Serial)
	return e.b
}

func playable() []uint16 {
	seen := map[uint16]bool{formatUndefined: true, formatFolder: true}
	out := []uint16{formatUndefined, formatFolder}
	for _, f := range formats {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (s *Server) storageInfo(id uint32) ([]byte, uint16) {
	n := s.tree.store(id)
	if n == nil {
		return nil, InvalidStorageID
	}
	total, free, err := n.free()
	if err != nil {
		return nil, StoreNotAvailable
	}
	var e encoder
	e.u16(3) // fixed RAM: a disk that can be written
	e.u16(2) // folders
	if n.store.ReadOnly {
		e.u16(1)
	} else {
		e.u16(0)
	}
	e.u64(total)
	e.u64(free)
	e.u32(all) // number of files is not limited
	e.str(n.store.Name)
	e.str(n.store.Name) // 5.2.2.8: other for each storage
	return e.b, OK
}

func (n *node) protection() uint16 {
	if n.store.ReadOnly {
		return 1
	}
	return 0
}

func (s *Server) objectInfo(h uint32) ([]byte, uint16) {
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	n := s.tree.nodes[h]
	if n == nil {
		return nil, InvalidObjectHandle
	}
	var e encoder
	e.u32(n.storeID)
	e.u16(n.format())
	e.u16(n.protection())
	e.u32(uint32(min(n.size, all)))
	e.u16(0) // no thumbnail, no picture sizes
	for i := 0; i < 6; i++ {
		e.u32(0)
	}
	e.u32(n.parentHandle())
	if n.dir {
		e.u16(1) // a normal folder
	} else {
		e.u16(0)
	}
	e.u32(0)
	e.u32(0)
	e.str(n.name)
	date := formatDate(n.mtime)
	e.str(date)
	e.str(date)
	e.str("")
	return e.b, OK
}

type prop struct {
	code, typ uint16
	set       bool
	value     func(e *encoder, n *node)
}

// The properties of an object, all formats have the same.
var props = []prop{
	{propStorageID, typeU32, false, func(e *encoder, n *node) { e.u32(n.storeID) }},
	{propFormat, typeU16, false, func(e *encoder, n *node) { e.u16(n.format()) }},
	{propProtection, typeU16, false, func(e *encoder, n *node) { e.u16(n.protection()) }},
	{propSize, typeU64, false, func(e *encoder, n *node) { e.u64(uint64(n.size)) }},
	{propFileName, typeStr, true, func(e *encoder, n *node) { e.str(n.name) }},
	{propDateModified, typeStr, true, func(e *encoder, n *node) { e.str(formatDate(n.mtime)) }},
	{propParent, typeU32, false, func(e *encoder, n *node) { e.u32(n.parentHandle()) }},
	{propPersistentUID, typeU128, false, func(e *encoder, n *node) { e.b = append(e.b, n.uid()...) }},
	{propName, typeStr, false, func(e *encoder, n *node) { e.str(n.name) }},
}

func propCodes() []uint16 {
	var out []uint16
	for _, p := range props {
		out = append(out, p.code)
	}
	return out
}

func findProp(code uint16) *prop {
	for i := range props {
		if props[i].code == code {
			return &props[i]
		}
	}
	return nil
}

func propDesc(code uint16) ([]byte, uint16) {
	p := findProp(code)
	if p == nil {
		return nil, InvalidObjectPropCode
	}
	var e encoder
	e.u16(p.code)
	e.u16(p.typ)
	if p.set {
		e.u8(1)
	} else {
		e.u8(0)
	}
	e.b = append(e.b, make([]byte, map[uint16]int{typeU16: 2, typeU32: 4, typeU64: 8, typeU128: 16, typeStr: 1}[p.typ])...)
	e.u32(0)
	switch code {
	case propProtection:
		e.u8(2)
		e.u16(2)
		e.u16(0)
		e.u16(1)
	case propDateModified:
		e.u8(3)
	default:
		e.u8(0)
	}
	return e.b, OK
}

func (s *Server) propValue(h uint32, code uint16) ([]byte, uint16) {
	p := findProp(code)
	if p == nil {
		return nil, InvalidObjectPropCode
	}
	s.tree.mu.Lock()
	defer s.tree.mu.Unlock()
	n := s.tree.nodes[h]
	if n == nil {
		return nil, InvalidObjectHandle
	}
	var e encoder
	p.value(&e, n)
	return e.b, OK
}

// propList gives properties of many objects at once, E.2.1.
func (s *Server) propList(q Request) ([]byte, uint16) {
	h, format, code, depth := q.param(0), q.param(1), q.param(2), q.param(4)
	if code == 0 {
		if q.param(3) == 0 {
			return nil, ParameterNotSupported
		}
		return nil, SpecificationByGroupUnsupp
	}
	want := props
	if code != all {
		p := findProp(uint16(code))
		if p == nil {
			return nil, ObjectPropNotSupported
		}
		want = []prop{*p}
	}
	if h == all {
		h, depth = 0, all
	}
	e := encoder{b: make([]byte, 4)}
	count := uint32(0)
	add := func(n *node) {
		if format != 0 && uint32(n.format()) != format {
			return
		}
		for _, p := range want {
			e.u32(n.handle)
			e.u16(p.code)
			e.u16(p.typ)
			p.value(&e, n)
			count++
		}
	}
	levels := int(int32(depth)) // all: -1, no limit
	t := s.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	if h == 0 {
		for _, r := range t.stores {
			if r.present() {
				t.walk(r, levels, add)
			}
		}
	} else {
		n := t.nodes[h]
		if n == nil {
			return nil, InvalidObjectHandle
		}
		add(n)
		t.walk(n, levels, add)
	}
	c := encoder{}
	c.u32(count)
	copy(e.b, c.b)
	return e.b, OK
}

// setProps changes the name or the date.
func (c *Session) setProps(q Request) (uint16, []uint32, error) {
	d, err := c.dataset(q)
	if err != nil {
		return 0, nil, err
	}
	if q.Op == OpSetObjectPropValue {
		rc := InvalidObjectPropCode
		if p := findProp(uint16(q.param(1))); p != nil {
			rc = int(c.setProp(q.param(0), p, p.typ, d))
		}
		return uint16(rc), nil, nil
	}
	n := d.u32()
	for i := uint32(0); i < n; i++ {
		h, code, typ := d.u32(), d.u16(), d.u16()
		if d.err != nil {
			return InvalidDataset, []uint32{i}, nil
		}
		p := findProp(code)
		if p == nil {
			return ObjectPropNotSupported, []uint32{i}, nil
		}
		if rc := c.setProp(h, p, typ, d); rc != OK {
			return rc, []uint32{i}, nil
		}
	}
	return OK, []uint32{0}, nil
}

func (c *Session) setProp(h uint32, p *prop, typ uint16, d *decoder) uint16 {
	if !p.set {
		return AccessDenied
	}
	if typ != p.typ {
		return InvalidObjectPropFormat
	}
	v := d.str()
	if d.err != nil {
		return InvalidObjectPropFormat
	}
	t := c.tree
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.nodes[h]
	if n == nil {
		return InvalidObjectHandle
	}
	if n.store.ReadOnly {
		return StoreReadOnly
	}
	var err error
	if p.code == propFileName {
		if !goodName(v) {
			return InvalidObjectPropValue
		}
		err = t.rename(n, n.parent, v)
	} else {
		when, ok := parseDate(v)
		if !ok {
			return InvalidObjectPropValue
		}
		if err = chtimes(n.path(), when); err == nil {
			n.mtime = when
		}
	}
	if err != nil {
		return code(err)
	}
	t.changed(c, EventObjectInfoChanged, h)
	return OK
}

func (c *Session) deviceProp(prop uint16, desc bool) ([]byte, uint16) {
	var e encoder
	v, set := c.dev.Name, uint8(0)
	switch prop {
	case devFriendlyName:
	case devSyncPartner:
		v, set = c.partner, 1
	default:
		return nil, DevicePropNotSupported
	}
	if desc {
		e.u16(prop)
		e.u16(typeStr)
		e.u8(set)
		if set == 0 {
			e.str(v)
		} else {
			e.str("")
		}
	}
	e.str(v)
	if desc {
		e.u8(0)
	}
	return e.b, OK
}

func (c *Session) setDeviceProp(q Request) (uint16, []uint32, error) {
	d, err := c.dataset(q)
	if err != nil {
		return 0, nil, err
	}
	switch q.param(0) {
	case devSyncPartner:
		v := d.str()
		if d.err != nil {
			return InvalidDevicePropFormat, nil, nil
		}
		c.partner = v
		return OK, nil, nil
	case devFriendlyName:
		return AccessDenied, nil, nil // it is in the configuration
	}
	return DevicePropNotSupported, nil, nil
}

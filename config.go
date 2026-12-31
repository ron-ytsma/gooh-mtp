package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ron-ytsma/gooh-mtp/mtp"
)

// config is the yaml file, examples/gooh-mtp.yaml explains it.
type config struct {
	Device struct {
		Name         string `yaml:"name"`
		Manufacturer string `yaml:"manufacturer"`
		Model        string `yaml:"model"`
		Version      string `yaml:"version"`
		Serial       string `yaml:"serial"`
	} `yaml:"device"`
	USB *struct {
		FunctionFS string `yaml:"functionfs"`
		Gadget     *struct {
			Vendor     uint16 `yaml:"vendor"`
			Product    uint16 `yaml:"product"`
			Controller string `yaml:"controller"`
		} `yaml:"gadget"`
	} `yaml:"usb"`
	TCP *struct {
		Listen string `yaml:"listen"`
	} `yaml:"tcp"`
	Storages []storage `yaml:"storages"`
	OnChange []string  `yaml:"on_change"`
}

type storage struct {
	Name     string `yaml:"name"`
	Path     string `yaml:"path"`
	ReadOnly bool   `yaml:"read_only"`
	Hidden   bool   `yaml:"hidden"`
	Owner    string `yaml:"owner"`
	FileMode mode   `yaml:"file_mode"`
	DirMode  mode   `yaml:"dir_mode"`
}

// mode is octal, with or without the 0 in front: 0644 and "644" are the same.
type mode fs.FileMode

func (m *mode) UnmarshalYAML(n *yaml.Node) error {
	v, err := strconv.ParseUint(strings.TrimPrefix(n.Value, "0o"), 8, 32)
	if err != nil || v > 0o777 {
		return fmt.Errorf("line %d: %q is not a mode like 0644", n.Line, n.Value)
	}
	*m = mode(v)
	return nil
}

func load(path string) (*config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(b)
}

func parse(b []byte) (*config, error) {
	c := &config{}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true) // a typing error is not silently nothing
	if err := d.Decode(c); err != nil {
		return nil, err
	}
	if len(c.Storages) == 0 {
		return nil, fmt.Errorf("no storages: which folder should the PC see?")
	}
	if c.USB == nil && c.TCP == nil {
		return nil, fmt.Errorf("no usb and no tcp: how does the PC reach us?")
	}
	if c.USB != nil && c.USB.FunctionFS == "" {
		c.USB.FunctionFS = "/dev/ffs-mtp"
	}
	if c.USB != nil && c.USB.Gadget != nil {
		if g := c.USB.Gadget; g.Vendor == 0 || g.Product == 0 {
			return nil, fmt.Errorf("usb: gadget needs a vendor and a product number")
		}
	}
	if c.TCP != nil && c.TCP.Listen == "" {
		return nil, fmt.Errorf("tcp: listen is empty")
	}
	if len(c.OnChange) > 0 && !filepath.IsAbs(c.OnChange[0]) {
		return nil, fmt.Errorf("on_change: %q does not start with a /", c.OnChange[0])
	}
	host, _ := os.Hostname()
	or := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	or(&c.Device.Name, host)
	or(&c.Device.Manufacturer, "gooh-mtp")
	or(&c.Device.Model, c.Device.Name)
	or(&c.Device.Version, version)
	or(&c.Device.Serial, serial())
	if s, err := hex.DecodeString(c.Device.Serial); err != nil || len(s) != 16 {
		// MTP wants exactly 32 hexadecimal digits
		c.Device.Serial = digits(c.Device.Serial)
	}
	names := map[string]bool{}
	for i := range c.Storages {
		s := &c.Storages[i]
		if !filepath.IsAbs(s.Path) {
			return nil, fmt.Errorf("storage %q: path %q does not start with a /", s.Name, s.Path)
		}
		s.Path = filepath.Clean(s.Path)
		or(&s.Name, filepath.Base(s.Path))
		if names[s.Name] {
			return nil, fmt.Errorf("two storages have the name %q", s.Name)
		}
		names[s.Name] = true
	}
	return c, nil
}

func digits(s string) string {
	h := sha256.Sum256([]byte("gooh-mtp " + s))
	return strings.ToUpper(hex.EncodeToString(h[:16]))
}

// serial is the same after a restart. The machine id itself is private, so only something made of it goes out.
func serial() string {
	if b, err := os.ReadFile("/etc/machine-id"); err == nil {
		return digits(strings.TrimSpace(string(b)))
	}
	return digits("")
}

func (c *config) storages() ([]mtp.Storage, error) {
	var out []mtp.Storage
	for _, s := range c.Storages {
		m := mtp.Storage{Name: s.Name, Path: s.Path, ReadOnly: s.ReadOnly, Hidden: s.Hidden, FileMode: 0o644, DirMode: 0o755}
		if s.FileMode != 0 {
			m.FileMode = fs.FileMode(s.FileMode)
		}
		if s.DirMode != 0 {
			m.DirMode = fs.FileMode(s.DirMode)
		}
		var err error
		if m.UID, m.GID, err = owner(s.Owner); err != nil {
			return nil, fmt.Errorf("storage %q: %w", s.Name, err)
		}
		out = append(out, m)
	}
	return out, nil
}

// owner of "user", "user:group" or ":group", names or numbers. -1: not said.
func owner(s string) (uid, gid int, err error) {
	uid, gid = -1, -1
	u, g, _ := strings.Cut(s, ":")
	if u != "" {
		if uid, err = strconv.Atoi(u); err != nil {
			i, err := user.Lookup(u)
			if err != nil {
				return -1, -1, err
			}
			uid, _ = strconv.Atoi(i.Uid)
			if g == "" {
				gid, _ = strconv.Atoi(i.Gid)
			}
		}
	}
	if g != "" {
		if gid, err = strconv.Atoi(g); err != nil {
			i, err := user.LookupGroup(g)
			if err != nil {
				return -1, -1, err
			}
			gid, _ = strconv.Atoi(i.Gid)
		}
	}
	return uid, gid, nil
}

package main

import (
	"os"
	"strings"
	"testing"
)

func TestExample(t *testing.T) {
	b, err := os.ReadFile("examples/gooh-mtp.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if c.USB.Gadget.Vendor != 0x1d6b || c.TCP != nil || len(c.Device.Serial) != 32 || c.Storages[0].Name != "Music" {
		t.Fatalf("%+v", c)
	}
	s, err := c.storages()
	if err != nil || s[0].FileMode != 0o644 || s[0].UID != -1 {
		t.Fatal(s, err)
	}
}

func TestConfig(t *testing.T) {
	c, err := parse([]byte("tcp: {listen: ':1'}\nstorages: [{path: /a/b/, file_mode: 0600, dir_mode: 0o700, owner: '12:34'}]"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.storages()
	if err != nil || s[0].Name != "b" || s[0].Path != "/a/b" || s[0].FileMode != 0o600 || s[0].DirMode != 0o700 || s[0].UID != 12 || s[0].GID != 34 {
		t.Fatalf("%+v %v", s, err)
	}
	for wrong, says := range map[string]string{
		"":                                "EOF",
		"tcp: {listen: ':1'}":             "no storages",
		"storages: [{path: /a}]":          "no usb and no tcp",
		"tcp: {}\nstorages: [{path: /a}]": "listen is empty",
		"usb: {}\nstorages: [{path: a}]":  "does not start with",
		"usb: {}\nstorages: [{pth: /a}]":  "pth",
		"usb: {}\nstorages: [{path: /a}]\non_change: [mpc, update]": "does not start with",
		"usb: {}\nstorages: [{path: /a, file_mode: 999}]":           "not a mode",
		"usb: {gadget: {}}\nstorages: [{path: /a}]":                 "needs a vendor",
		"usb: {}\nstorages: [{path: /a/x}, {path: /b/x}]":           "two storages",
	} {
		if _, err := parse([]byte(wrong)); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%q gives %v, not %q", wrong, err, says)
		}
	}
}

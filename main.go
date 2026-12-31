// gooh-mtp shows folders of a Linux board to a PC, over a USB cable (MTP, as phones do) or over TCP.
package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/ron-ytsma/gooh-mtp/mtp"
	"github.com/ron-ytsma/gooh-mtp/ptpip"
	"github.com/ron-ytsma/gooh-mtp/usb"
)

var version = "dev"

func main() {
	path := flag.String("config", "/etc/gooh-mtp.yaml", "configuration")
	verbose := flag.Bool("v", false, "log every request")
	check := flag.Bool("check", false, "only look if the configuration is right")
	show := flag.Bool("version", false, "show the version")
	flag.Parse()
	log.SetFlags(0) // systemd adds the time
	if *show {
		fmt.Println(version)
		return
	}
	c, err := load(*path)
	if err != nil {
		log.Fatalf("%s: %v", *path, err)
	}
	storages, err := c.storages()
	if err != nil {
		log.Fatalf("%s: %v", *path, err)
	}
	if *check {
		return
	}
	if err := run(c, storages, *verbose); err != nil {
		log.Fatal(err)
	}
}

func run(c *config, storages []mtp.Storage, verbose bool) error {
	d := c.Device
	s, err := mtp.NewServer(mtp.Device{Name: d.Name, Manufacturer: d.Manufacturer, Model: d.Model, Version: d.Version, Serial: d.Serial}, storages)
	if err != nil {
		return err
	}
	s.Verbose = verbose
	if len(c.OnChange) > 0 {
		s.Changed = after(quiet, c.OnChange)
	}
	failed := make(chan error, 2)
	if c.TCP != nil {
		n, err := net.Listen("tcp", c.TCP.Listen)
		if err != nil {
			return err
		}
		if a := n.Addr().(*net.TCPAddr); !a.IP.IsLoopback() {
			log.Printf("tcp: everybody who reaches %v can read and change the files, MTP has no password", a)
		}
		l := &ptpip.Listener{Name: d.Name}
		id, _ := hex.DecodeString(d.Serial)
		copy(l.GUID[:], id)
		go func() { failed <- l.Run(n, s) }()
	}
	if u := c.USB; u != nil {
		var g usb.Gadget
		if u.Gadget != nil {
			g = usb.Gadget{Vendor: u.Gadget.Vendor, Product: u.Gadget.Product, Controller: u.Gadget.Controller,
				Manufacturer: d.Manufacturer, Model: d.Model, Serial: d.Serial}
			defer g.Remove(u.FunctionFS)
			if err := g.Prepare(u.FunctionFS); err != nil {
				return err
			}
		}
		f, err := usb.Open(u.FunctionFS)
		if err != nil {
			return err
		}
		go func() { failed <- f.Run(s) }()
		if u.Gadget != nil {
			if err := g.Connect(); err != nil {
				return err
			}
		}
	}
	ready()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	select {
	case <-stop:
		return nil
	case err := <-failed:
		return err
	}
}

// ready tells systemd (Type=notify) that a PC may come, so the USB device can be connected after this service.
func ready() {
	if a := os.Getenv("NOTIFY_SOCKET"); a != "" {
		if c, err := net.Dial("unixgram", a); err == nil {
			fmt.Fprint(c, "READY=1")
			c.Close()
		}
	}
}

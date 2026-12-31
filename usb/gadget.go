package usb

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Gadget is a USB device with only MTP in it. For a device that has more (sound, network) something else makes it,
// and gives us the FunctionFS mount.
type Gadget struct {
	Vendor, Product             uint16
	Manufacturer, Model, Serial string
	Controller                  string // of /sys/class/udc, empty: the first
}

const gadgetDir = "/sys/kernel/config/usb_gadget/gooh-mtp"

// Prepare makes the device and mounts FunctionFS. Connect it after Open.
func (g Gadget) Prepare(mount string) error {
	g.Remove(mount)
	if _, err := os.Stat("/sys/kernel/config/usb_gadget"); err != nil {
		return fmt.Errorf("no USB gadget support, load the kernel module libcomposite: %w", err)
	}
	for _, d := range []string{"", "strings/0x409", "configs/c.1", "configs/c.1/strings/0x409", "functions/ffs.mtp"} {
		if err := os.Mkdir(filepath.Join(gadgetDir, d), 0o755); err != nil && !os.IsExist(err) {
			return err
		}
	}
	for _, f := range [][2]string{
		{"idVendor", fmt.Sprintf("%#04x", g.Vendor)}, {"idProduct", fmt.Sprintf("%#04x", g.Product)},
		{"strings/0x409/manufacturer", g.Manufacturer}, {"strings/0x409/product", g.Model},
		{"strings/0x409/serialnumber", g.Serial}, {"configs/c.1/strings/0x409/configuration", "MTP"},
	} {
		if err := os.WriteFile(filepath.Join(gadgetDir, f[0]), []byte(f[1]), 0o644); err != nil {
			return err
		}
	}
	if err := os.Symlink(gadgetDir+"/functions/ffs.mtp", gadgetDir+"/configs/c.1/ffs.mtp"); err != nil {
		return err
	}
	if err := os.MkdirAll(mount, 0o755); err != nil {
		return err
	}
	if err := syscall.Mount("mtp", mount, "functionfs", 0, ""); err != nil {
		return fmt.Errorf("mount functionfs on %s: %w", mount, err)
	}
	return nil
}

// Connect gives the device to the controller, now a PC can see it.
func (g Gadget) Connect() error {
	c := g.Controller
	for i := 0; c == "" && i < 50; i++ {
		if l, _ := os.ReadDir("/sys/class/udc"); len(l) > 0 {
			c = l[0].Name()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if c == "" {
		return fmt.Errorf("no USB port that can be a device, /sys/class/udc is empty")
	}
	if err := os.WriteFile(gadgetDir+"/UDC", []byte(c), 0o644); err != nil {
		return fmt.Errorf("USB controller %s: %w", c, err)
	}
	return nil
}

// Remove takes away what Prepare made, also of a run that did not end well.
func (g Gadget) Remove(mount string) {
	if _, err := os.Stat(gadgetDir); err != nil {
		return
	}
	os.WriteFile(gadgetDir+"/UDC", []byte("\n"), 0o644)
	os.Remove(gadgetDir + "/configs/c.1/ffs.mtp")
	if m, err := os.ReadFile("/proc/mounts"); err == nil && strings.Contains(string(m), " "+mount+" functionfs ") {
		syscall.Unmount(mount, syscall.MNT_DETACH)
	}
	for _, d := range []string{"configs/c.1/strings/0x409", "configs/c.1", "functions/ffs.mtp", "strings/0x409", ""} {
		os.Remove(filepath.Join(gadgetDir, d))
	}
}

# gooh-mtp

Plug a Linux board into a PC and browse its folders, as with a phone. One Go program and one YAML file,
no scripts and no C libraries. MIT licence.

MTP (Media Transfer Protocol) has two sides. This is the device side, the "responder".

    storages:
      - name: Music
        path: /srv/music
    usb:
      gadget: {vendor: 0x1d6b, product: 0x0100}

    go install github.com/ron-ytsma/gooh-mtp@latest
    gooh-mtp -config gooh-mtp.yaml

Or for a board: `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build`. `examples/` has all settings, a systemd service
and a recipe for Yocto.

## USB

Needs a USB port that can be a device, and a kernel with FunctionFS (`CONFIG_USB_CONFIGFS_F_FS`).

- **MTP alone:** with `gadget` the program makes the USB device itself.
- **MTP next to sound, network, ...:** something else makes the device and mounts FunctionFS. Leave `gadget` out.
  Start this program first (`Type=notify` tells when it is ready), then connect the device to its controller.

## Transports

The protocol does not care how its messages travel. In the code that is the `Link` in `mtp/server.go`.

| | here | |
|---|---|---|
| USB | yes, `usb/` | full, high and super speed |
| TCP | yes, `ptpip/` | PTP/IP, port 15740. No password in the protocol: only for a network that you trust |
| Bluetooth | no | |

## Good to know

- Nothing is written over: a PC has to delete a file first. A copy gets its name when it is complete.
- Symbolic links are not shown, they could point outside of the folder.
- A PC can change a file in place and read above 4 GB (the Android extension).
- Changes on the board are reported to the PC, for folders that it has open.
- Dates go out with the time zone of the board. libmtp ignores that zone, so set the board to the zone of the PC.
- Not there: thumbnails, song titles, playlists.

## Tested

Rock 5A (RK3588, Linux 6.18) with Linux PCs: gvfs/libmtp, go-mtpfs, and gphoto2 over TCP.
Not tested: Windows, macOS, uploads above 4 GB.

    go test ./...

## Sources

Written from the MTP 1.1 specification of the USB-IF and the FunctionFS documentation of the kernel.

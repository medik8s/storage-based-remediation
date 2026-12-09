//go:build linux

package blockpernode

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockdevice"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type Device struct {
	file *os.File
}

// OpenDevice opens the watcher device read-only. The future agent requests write access for its own device.
func OpenDevice(path string, writable bool) (*Device, error) {
	flags := unix.O_RDONLY | unix.O_DIRECT | unix.O_CLOEXEC
	if writable {
		flags = unix.O_RDWR | unix.O_DIRECT | unix.O_CLOEXEC
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.Mode()&os.ModeDevice == 0 || info.Mode()&os.ModeCharDevice != 0 {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not a block device", path)
	}
	return &Device{file: f}, nil
}

func (d *Device) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	b := blockdevice.DirectIOAlloc(sbdprotocol.PerNodeHeartbeatSlotSize)
	n, err := d.file.ReadAt(b, 0)
	if err != nil {
		return sbdprotocol.PerNodeHeartbeat{}, err
	}
	if n != len(b) {
		return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("short probe read: %d", n)
	}
	frame, err := sbdprotocol.UnmarshalPerNodeHeartbeat(b)
	if err != nil {
		return frame, fmt.Errorf("%w: %w", ErrHeartbeatDecode, err)
	}
	return frame, nil
}

// WriteFrame writes one complete per-node heartbeat slot. The caller must
// serialize writes: this package never queues a second operation behind a
// blocked one.
func (d *Device) WriteFrame(h sbdprotocol.PerNodeHeartbeat) error {
	raw := sbdprotocol.MarshalPerNodeHeartbeat(h)
	b := blockdevice.DirectIOAlloc(len(raw))
	copy(b, raw)
	n, err := d.file.WriteAt(b, 0)
	if err != nil {
		return err
	}
	if n != len(b) {
		return fmt.Errorf("short probe write: %d", n)
	}
	return d.file.Sync()
}

func (d *Device) Close() error { return d.file.Close() }

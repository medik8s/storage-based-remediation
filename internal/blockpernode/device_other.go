//go:build !linux

package blockpernode

import (
	"fmt"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type Device struct{}

// OpenDevice opens the watcher device read-only. The future agent requests write access for its own device.
func OpenDevice(path string, writable bool) (*Device, error) {
	return nil, fmt.Errorf("per-node direct I/O requires Linux")
}
func (d *Device) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	return sbdprotocol.PerNodeHeartbeat{}, fmt.Errorf("per-node direct I/O requires Linux")
}
func (d *Device) WriteFrame(sbdprotocol.PerNodeHeartbeat) error {
	return fmt.Errorf("per-node direct I/O requires Linux")
}
func (d *Device) Close() error { return nil }

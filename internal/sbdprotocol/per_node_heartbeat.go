package sbdprotocol

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"github.com/google/uuid"
)

// The future agent writes one complete slot at offset zero. The watcher checks its version, size and checksum.
const (
	PerNodeHeartbeatSlotSize         = 4096
	PerNodeHeartbeatMessageSize      = 73
	PerNodeHeartbeatMessageType byte = 0x03
)

// Producer identifies a single writer process, including restarts within the same host boot.
type Producer struct {
	BootID      uuid.UUID `json:"bootID"`
	Incarnation uuid.UUID `json:"incarnation"`
}

func (p Producer) Valid() bool { return p.BootID != uuid.Nil && p.Incarnation != uuid.Nil }

// PerNodeHeartbeat is the frame the future agent encodes and the watcher decodes.
// CompletedSequence identifies the last verified probe before this submission.
type PerNodeHeartbeat struct {
	Producer          Producer
	Timestamp         uint64
	Sequence          uint64
	CompletedSequence uint64
}

func MarshalPerNodeHeartbeat(h PerNodeHeartbeat) []byte {
	b := make([]byte, PerNodeHeartbeatSlotSize)
	copy(b[:8], SBD_MAGIC)
	binary.LittleEndian.PutUint16(b[8:10], 1)
	b[10] = PerNodeHeartbeatMessageType
	binary.LittleEndian.PutUint16(b[11:13], 2)
	binary.LittleEndian.PutUint64(b[13:21], h.Timestamp)
	binary.LittleEndian.PutUint64(b[21:29], h.Sequence)
	binary.LittleEndian.PutUint64(b[29:37], h.CompletedSequence)
	copy(b[37:53], h.Producer.BootID[:])
	copy(b[53:69], h.Producer.Incarnation[:])
	binary.LittleEndian.PutUint32(b[69:73], crc32.ChecksumIEEE(b[:69]))
	return b
}

// UnmarshalPerNodeHeartbeat reads type 0x03 from the target's per-node probe device.
// UnmarshalHeartbeat and UnmarshalFence read the messages on shared storage.
func UnmarshalPerNodeHeartbeat(b []byte) (PerNodeHeartbeat, error) {
	if len(b) != PerNodeHeartbeatSlotSize || string(b[:8]) != SBD_MAGIC || binary.LittleEndian.Uint16(b[8:10]) != 1 || b[10] != PerNodeHeartbeatMessageType || binary.LittleEndian.Uint16(b[11:13]) != 2 {
		return PerNodeHeartbeat{}, fmt.Errorf("invalid per-node heartbeat header or length")
	}
	if binary.LittleEndian.Uint32(b[69:73]) != crc32.ChecksumIEEE(b[:69]) {
		return PerNodeHeartbeat{}, fmt.Errorf("invalid per-node heartbeat checksum")
	}
	h := PerNodeHeartbeat{Producer: Producer{BootID: uuid.UUID(b[37:53]), Incarnation: uuid.UUID(b[53:69])}, Timestamp: binary.LittleEndian.Uint64(b[13:21]), Sequence: binary.LittleEndian.Uint64(b[21:29]), CompletedSequence: binary.LittleEndian.Uint64(b[29:37])}
	if !h.Producer.Valid() || h.Sequence == 0 || h.CompletedSequence >= h.Sequence {
		return PerNodeHeartbeat{}, fmt.Errorf("invalid per-node writer or sequence")
	}
	return h, nil
}

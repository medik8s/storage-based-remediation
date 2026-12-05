package sbdprotocol

import (
	"encoding/binary"
	"hash/crc32"
	"testing"

	"github.com/google/uuid"
)

func TestPerNodeHeartbeatLayoutAndIntegrity(t *testing.T) {
	want := PerNodeHeartbeat{Producer: Producer{BootID: uuid.New(), Incarnation: uuid.New()}, Timestamp: 0x0102030405060708, Sequence: 41, CompletedSequence: 40}
	b := MarshalPerNodeHeartbeat(want)
	if len(b) != 4096 || b[13] != 8 || b[21] != 41 || b[29] != 40 || binary.LittleEndian.Uint32(b[69:73]) != crc32.ChecksumIEEE(b[:69]) {
		t.Fatal("invalid little-endian slot layout")
	}
	got, err := UnmarshalPerNodeHeartbeat(b)
	if err != nil || got != want {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	wrongType := append([]byte(nil), b...)
	wrongType[10] = SBD_MSG_TYPE_HEARTBEAT
	binary.LittleEndian.PutUint32(wrongType[69:73], crc32.ChecksumIEEE(wrongType[:69]))
	if _, err := UnmarshalPerNodeHeartbeat(wrongType); err == nil {
		t.Fatal("accepted a shared-storage heartbeat type with a valid checksum")
	}
	for _, offset := range []int{0, 8, 11, 21, 29, 37, 53, 69} {
		bad := append([]byte(nil), b...)
		bad[offset] ^= 1
		if _, err := UnmarshalPerNodeHeartbeat(bad); err == nil {
			t.Fatalf("accepted damaged offset %d", offset)
		}
	}
	for _, length := range []int{0, 33, 41, 4095} {
		if _, err := UnmarshalPerNodeHeartbeat(b[:length]); err == nil {
			t.Fatalf("accepted length %d", length)
		}
	}
	for _, value := range b[PerNodeHeartbeatMessageSize:] {
		if value != 0 {
			t.Fatal("nonzero slot padding")
		}
	}
	if SBD_SLOT_SIZE != 512 || SBD_HEADER_SIZE != 33 {
		t.Fatal("shared protocol changed")
	}
}

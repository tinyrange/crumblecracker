package amd64

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestBootMADTRoutesPITToKVMIOAPICPinZero(t *testing.T) {
	// ISA IRQs map to their own GSI unless the MADT supplies an override.
	for entries := buildBootMADT(1)[8:]; len(entries) > 0; {
		if len(entries) < 2 || entries[1] < 2 || int(entries[1]) > len(entries) {
			t.Fatalf("invalid MADT entry: %x", entries)
		}
		entry := entries[:entries[1]]
		entries = entries[len(entry):]
		if entry[0] != 2 {
			continue
		}
		if len(entry) != 10 {
			t.Fatalf("invalid interrupt source override: %x", entry)
		}
		gsi := binary.LittleEndian.Uint32(entry[4:])
		if entry[2] == 0 && entry[3] == 0 && gsi != 0 {
			t.Fatalf("MADT routes PIT IRQ0 to GSI %d, KVM delivers it to GSI 0", gsi)
		}
	}
}

func TestBootDSDTAdvertisesS5Poweroff(t *testing.T) {
	want := []byte{0x08, '_', 'S', '5', '_', 0x12, 0x08, 0x04, 0x0a, 0x05, 0x0a, 0x05, 0x00, 0x00}
	if got := buildBootDSDT(); !bytes.Equal(got, want) {
		t.Fatalf("DSDT = %x, want %x", got, want)
	}
}

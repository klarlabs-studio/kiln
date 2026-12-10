package loadavg

import (
	"encoding/binary"
	"testing"
)

func TestParseDarwin(t *testing.T) {
	raw := make([]byte, 24)
	binary.LittleEndian.PutUint32(raw[0:4], 71496) // 69.82 at scale 1024
	binary.LittleEndian.PutUint32(raw[4:8], 2048)
	binary.LittleEndian.PutUint64(raw[16:24], 1024)

	got, err := parseDarwin(raw)
	if err != nil || got < 69.81 || got > 69.83 {
		t.Fatalf("parseDarwin = %v, %v; want 69.82", got, err)
	}
	if _, err := parseDarwin(raw[:12]); err == nil {
		t.Error("a short reading must be an error, not a zero load")
	}
	binary.LittleEndian.PutUint64(raw[16:24], 0)
	if _, err := parseDarwin(raw); err == nil {
		t.Error("a zero scale must be an error")
	}
}

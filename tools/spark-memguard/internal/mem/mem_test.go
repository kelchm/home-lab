package mem

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleMeminfo = `MemTotal:       131072000 kB
MemFree:         2097152 kB
MemAvailable:    8388608 kB
Buffers:          131072 kB
Cached:          4194304 kB
`

const sampleZoneinfo64K = `Node 0, zone      DMA
  pages free     1024
        min      256
  pagesets
    cpu: 0
              count: 100
              high:  378
              batch: 63
      vm stats threshold: 125
    cpu: 1
              count: 200
              high:  378
              batch: 63
      vm stats threshold: 125
  node_unmapped 0
  all_unreclaimable? no
Node 0, zone   Normal
  pages free     65536
        min      4096
  pagesets
    cpu: 0
              count: 16384
              high:  32768
              batch: 63
      vm stats threshold: 125
    cpu: 1
              count: 16084
              high:  32768
              batch: 63
      vm stats threshold: 125
  node_unmapped 0
`

const samplePSI = `some avg10=12.34 avg60=5.67 avg300=1.23 total=9876543
full avg10=4.56 avg60=2.10 avg300=0.50 total=1234567
`

func TestReadSnapshot64KPages(t *testing.T) {
	procRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(procRoot, "meminfo"), []byte(sampleMeminfo), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "zoneinfo"), []byte(sampleZoneinfo64K), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "pressure"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "pressure", "memory"), []byte(samplePSI), 0o600); err != nil {
		t.Fatal(err)
	}

	const pageSize64K = 65536
	reader := NewReader(procRoot, pageSize64K)
	snap, err := reader.Read()
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}

	wantTotal := uint64(131072000) * 1024
	wantAvail := uint64(8388608) * 1024 // 8 GiB
	// Parked pages: 100 + 200 + 16384 + 16084 = 32768 pages * 64 KiB = 2 GiB
	wantParked := uint64(32768) * pageSize64K
	wantEffective := wantAvail + wantParked // 10 GiB

	if snap.MemTotalBytes != wantTotal {
		t.Errorf("MemTotalBytes = %d, want %d", snap.MemTotalBytes, wantTotal)
	}
	if snap.MemAvailableBytes != wantAvail {
		t.Errorf("MemAvailableBytes = %d, want %d", snap.MemAvailableBytes, wantAvail)
	}
	if snap.ParkedBytes != wantParked {
		t.Errorf("ParkedBytes = %d, want %d", snap.ParkedBytes, wantParked)
	}
	if snap.EffectiveAvailBytes != wantEffective {
		t.Errorf("EffectiveAvailBytes = %d, want %d", snap.EffectiveAvailBytes, wantEffective)
	}
	if snap.PSI.Some.Avg10 != 12.34 || snap.PSI.Some.Total != 9876543 {
		t.Errorf("PSI.Some = %+v, unexpected", snap.PSI.Some)
	}
	if snap.PSI.Full.Avg10 != 4.56 || snap.PSI.Full.Total != 1234567 {
		t.Errorf("PSI.Full = %+v, unexpected", snap.PSI.Full)
	}
}

func TestEffectiveAvailableCapsAtMemTotal(t *testing.T) {
	const total = uint64(128) << 30
	const avail = uint64(127) << 30
	const parked = uint64(4) << 30

	got := EffectiveAvailable(total, avail, parked)
	if got != total {
		t.Fatalf("EffectiveAvailable = %d, want cap %d", got, total)
	}
}

func TestParseZoneinfoIgnoresCountOutsidePagesets(t *testing.T) {
	raw := `Node 0, zone Normal
  count: 999999
  pagesets
    cpu: 0
              count: 16
              high:  64
              batch: 8
  node_unmapped 10
  count: 888888
`
	got, err := ParseZoneinfoParkedBytes(strings.NewReader(raw), 65536)
	if err != nil {
		t.Fatalf("ParseZoneinfoParkedBytes failed: %v", err)
	}
	want := uint64(16) * 65536
	if got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
}

func TestParseMeminfoMissingFieldErrors(t *testing.T) {
	if _, _, _, err := ParseMeminfo(strings.NewReader("MemTotal: 1024 kB\n")); err == nil {
		t.Fatal("expected error when MemAvailable is missing")
	}
	if _, _, _, err := ParseMeminfo(strings.NewReader("MemAvailable: 512 kB\n")); err == nil {
		t.Fatal("expected error when MemTotal is missing")
	}
}

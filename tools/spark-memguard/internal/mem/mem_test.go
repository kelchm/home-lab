package mem

import (
	"fmt"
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

func TestParseZoneinfoLinux618TwentyCPUs(t *testing.T) {
	var b strings.Builder
	b.WriteString("Node 0, zone      DMA\n")
	b.WriteString("  per-node stats\n")
	b.WriteString("      nr_inactive_anon 10\n")
	b.WriteString("  pages free     2048\n")
	b.WriteString("        min      256\n")
	b.WriteString("  pagesets\n")

	var wantPages uint64
	for cpu := 0; cpu < 20; cpu++ {
		dmaCount := uint64(10 + cpu)
		wantPages += dmaCount
		fmt.Fprintf(&b, "    cpu: %d\n", cpu)
		fmt.Fprintf(&b, "              count: %d\n", dmaCount)
		b.WriteString("              high:  378\n")
		b.WriteString("              batch: 63\n")
		b.WriteString("              high_min: 126\n")
		b.WriteString("              high_max: 756\n")
		b.WriteString("      vm stats threshold: 125\n")
	}
	b.WriteString("  node_unreclaimable:  0\n")
	b.WriteString("  start_pfn:           4096\n")
	b.WriteString("  count: 999999\n")

	b.WriteString("Node 0, zone   Normal\n")
	b.WriteString("  pages free     131072\n")
	b.WriteString("        min      8192\n")
	b.WriteString("  pagesets\n")
	for cpu := 0; cpu < 20; cpu++ {
		normalCount := uint64(1000 + cpu*50)
		wantPages += normalCount
		fmt.Fprintf(&b, "    cpu: %d\n", cpu)
		fmt.Fprintf(&b, "              count: %d\n", normalCount)
		b.WriteString("              high:  32768\n")
		b.WriteString("              batch: 63\n")
		b.WriteString("              high_min: 1024\n")
		b.WriteString("              high_max: 65536\n")
		b.WriteString("      vm stats threshold: 125\n")
	}
	b.WriteString("  node_unreclaimable:  0\n")
	b.WriteString("  start_pfn:           1048576\n")

	const pageSize64K = 65536
	got, err := ParseZoneinfoParkedBytes(strings.NewReader(b.String()), pageSize64K)
	if err != nil {
		t.Fatalf("ParseZoneinfoParkedBytes failed: %v", err)
	}
	want := wantPages * pageSize64K
	if got != want {
		t.Fatalf("ParseZoneinfoParkedBytes = %d (%d pages), want %d (%d pages)",
			got, got/pageSize64K, want, wantPages)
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

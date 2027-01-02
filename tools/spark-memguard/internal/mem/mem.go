package mem

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// PSIStat represents a single line ("some" or "full") of /proc/pressure/memory.
type PSIStat struct {
	Avg10  float64
	Avg60  float64
	Avg300 float64
	Total  uint64
}

// MemoryPSI holds parsed pressure stall information from /proc/pressure/memory.
type MemoryPSI struct {
	Some PSIStat
	Full PSIStat
}

// Snapshot is a point-in-time unified-memory reading from /proc.
type Snapshot struct {
	MemTotalBytes       uint64
	MemAvailableBytes   uint64
	MemFreeBytes        uint64
	ParkedBytes         uint64
	EffectiveAvailBytes uint64
	PSI                 MemoryPSI
}

// Reader reads memory telemetry from a procfs root.
type Reader struct {
	ProcRoot string
	PageSize uint64
}

// NewReader returns a Reader targeting the standard /proc mount and OS page size.
func NewReader(procRoot string, pageSize uint64) *Reader {
	if procRoot == "" {
		procRoot = "/proc"
	}
	if pageSize == 0 {
		ps := os.Getpagesize()
		if ps > 0 {
			pageSize = uint64(ps)
		} else {
			pageSize = 4096
		}
	}
	return &Reader{
		ProcRoot: procRoot,
		PageSize: pageSize,
	}
}

// EffectiveAvailable computes the GB10 unified-memory headroom:
// min(MemTotal, MemAvailable + parkedBytes), guarding against uint64 overflow.
func EffectiveAvailable(memTotal, memAvail, parked uint64) uint64 {
	if memAvail >= memTotal {
		return memTotal
	}
	headroom := memTotal - memAvail
	if parked >= headroom {
		return memTotal
	}
	return memAvail + parked
}

// Read collects /proc/meminfo, /proc/zoneinfo parked per-CPU pages, and
// /proc/pressure/memory in a single Snapshot.
func (r *Reader) Read() (Snapshot, error) {
	var snap Snapshot

	meminfoFile, err := os.Open(filepath.Join(r.ProcRoot, "meminfo"))
	if err != nil {
		return snap, fmt.Errorf("open meminfo: %w", err)
	}
	defer meminfoFile.Close()

	total, avail, free, err := ParseMeminfo(meminfoFile)
	if err != nil {
		return snap, fmt.Errorf("parse meminfo: %w", err)
	}
	snap.MemTotalBytes = total
	snap.MemAvailableBytes = avail
	snap.MemFreeBytes = free

	zoneinfoFile, err := os.Open(filepath.Join(r.ProcRoot, "zoneinfo"))
	if err == nil {
		parked, parseErr := ParseZoneinfoParkedBytes(zoneinfoFile, r.PageSize)
		_ = zoneinfoFile.Close()
		if parseErr != nil {
			return snap, fmt.Errorf("parse zoneinfo: %w", parseErr)
		}
		snap.ParkedBytes = parked
	} else if !errors.Is(err, os.ErrNotExist) {
		return snap, fmt.Errorf("open zoneinfo: %w", err)
	}

	snap.EffectiveAvailBytes = EffectiveAvailable(snap.MemTotalBytes, snap.MemAvailableBytes, snap.ParkedBytes)

	psiFile, err := os.Open(filepath.Join(r.ProcRoot, "pressure", "memory"))
	if err == nil {
		psi, parseErr := ParseMemoryPSI(psiFile)
		_ = psiFile.Close()
		if parseErr != nil {
			return snap, fmt.Errorf("parse memory psi: %w", parseErr)
		}
		snap.PSI = psi
	} else if !errors.Is(err, os.ErrNotExist) {
		return snap, fmt.Errorf("open memory psi: %w", err)
	}

	return snap, nil
}

// ParseMeminfo extracts MemTotal, MemAvailable, and MemFree (in bytes) from /proc/meminfo.
func ParseMeminfo(r io.Reader) (memTotal, memAvail, memFree uint64, err error) {
	var haveTotal, haveAvail bool
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "MemTotal:"):
			v, parseErr := parseMeminfoKiB(line)
			if parseErr != nil {
				return 0, 0, 0, fmt.Errorf("MemTotal: %w", parseErr)
			}
			memTotal = v
			haveTotal = true
		case strings.HasPrefix(line, "MemAvailable:"):
			v, parseErr := parseMeminfoKiB(line)
			if parseErr != nil {
				return 0, 0, 0, fmt.Errorf("MemAvailable: %w", parseErr)
			}
			memAvail = v
			haveAvail = true
		case strings.HasPrefix(line, "MemFree:"):
			v, parseErr := parseMeminfoKiB(line)
			if parseErr != nil {
				return 0, 0, 0, fmt.Errorf("MemFree: %w", parseErr)
			}
			memFree = v
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, 0, err
	}
	if !haveTotal {
		return 0, 0, 0, errors.New("missing MemTotal field")
	}
	if !haveAvail {
		return 0, 0, 0, errors.New("missing MemAvailable field")
	}
	return memTotal, memAvail, memFree, nil
}

func parseMeminfoKiB(line string) (uint64, error) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, fmt.Errorf("malformed line %q", line)
	}
	kib, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse value in %q: %w", line, err)
	}
	return kib * 1024, nil
}

// ParseZoneinfoParkedBytes sums all per-CPU pageset counts in /proc/zoneinfo
// and converts pages to bytes using pageSize.
func ParseZoneinfoParkedBytes(r io.Reader, pageSize uint64) (uint64, error) {
	var totalPages uint64
	inPagesets := false

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		rawLine := scanner.Text()
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		if trimmed == "pagesets" {
			inPagesets = true
			continue
		}
		if !inPagesets {
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "count:"):
			fields := strings.Fields(trimmed)
			if len(fields) < 2 {
				return 0, fmt.Errorf("malformed pageset count line %q", trimmed)
			}
			pages, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse pageset count %q: %w", trimmed, err)
			}
			totalPages += pages
		case strings.HasPrefix(trimmed, "cpu:"),
			strings.HasPrefix(trimmed, "high:"),
			strings.HasPrefix(trimmed, "batch:"),
			strings.HasPrefix(trimmed, "high_min:"),
			strings.HasPrefix(trimmed, "high_max:"),
			strings.HasPrefix(trimmed, "vm stats threshold:"),
			strings.HasPrefix(trimmed, "vm stats"):
			// Stay within pagesets block across Linux 6.x per-CPU fields.
		case strings.HasPrefix(trimmed, "Node "),
			strings.HasPrefix(trimmed, "node_unreclaimable"),
			strings.HasPrefix(trimmed, "node_unmapped"),
			strings.HasPrefix(trimmed, "all_unreclaimable"),
			strings.HasPrefix(trimmed, "start_pfn"):
			// Explicit end of pagesets block or start of next zone/node.
			inPagesets = false
		default:
			// Stay inside pagesets for deeply indented (4+ spaces) per-CPU keys
			// introduced by newer kernels, and exit on any top-level zone header.
			if !strings.HasPrefix(rawLine, "    ") {
				inPagesets = false
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return totalPages * pageSize, nil
}

// ParseMemoryPSI parses /proc/pressure/memory into some and full PSI metrics.
func ParseMemoryPSI(r io.Reader) (MemoryPSI, error) {
	var psi MemoryPSI
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		stat, err := parsePSIFields(fields[1:])
		if err != nil {
			return psi, fmt.Errorf("parse %q line: %w", fields[0], err)
		}
		switch fields[0] {
		case "some":
			psi.Some = stat
		case "full":
			psi.Full = stat
		}
	}
	if err := scanner.Err(); err != nil {
		return psi, err
	}
	return psi, nil
}

func parsePSIFields(fields []string) (PSIStat, error) {
	var s PSIStat
	for _, field := range fields {
		k, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch k {
		case "avg10":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return s, err
			}
			s.Avg10 = f
		case "avg60":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return s, err
			}
			s.Avg60 = f
		case "avg300":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return s, err
			}
			s.Avg300 = f
		case "total":
			u, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return s, err
			}
			s.Total = u
		}
	}
	return s, nil
}

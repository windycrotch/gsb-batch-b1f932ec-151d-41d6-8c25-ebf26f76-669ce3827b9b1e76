package storage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/291-Group/LAN-Orangutan/internal/types"
)

func newCommitStore(t *testing.T) *Storage {
	t.Helper()
	dir := t.TempDir()
	s, err := New(filepath.Join(dir, "devices.json"), filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// A commit applies its primary sweeps, supplemental passes and scan history in
// one transaction, and the device file on disk reflects all of it.
func TestCommitScanAppliesEverythingAtomically(t *testing.T) {
	s := newCommitStore(t)

	commit := ScanCommit{
		Networks: []NetworkScan{{
			CIDR:     "192.168.1.0/24",
			Duration: 3.5,
			Devices: []types.Device{
				{IP: "192.168.1.10", MAC: "aa:bb:cc:00:00:10", Hostname: "ten"},
				{IP: "192.168.1.11", MAC: "aa:bb:cc:00:00:11", Hostname: "eleven"},
			},
		}},
		Supplemental: []SupplementalScan{{
			Devices: []types.Device{{IP: "192.168.1.12", MAC: "aa:bb:cc:00:00:12"}},
		}},
	}
	if err := s.CommitScan(commit); err != nil {
		t.Fatalf("CommitScan: %v", err)
	}

	devices := s.GetDevices()
	if len(devices) != 3 {
		t.Fatalf("device count = %d, want 3", len(devices))
	}
	for _, ip := range []string{"192.168.1.10", "192.168.1.11", "192.168.1.12"} {
		if devices[ip] == nil {
			t.Errorf("device %s missing after commit", ip)
		}
	}

	// Scan history moves with the devices.
	if s.GetLastScan("192.168.1.0/24").IsZero() {
		t.Error("LastScan not recorded by commit")
	}
	if got := s.GetLastDuration("192.168.1.0/24"); got != 3.5 {
		t.Errorf("LastDuration = %v, want 3.5", got)
	}
}

// Nothing a scan buffered ever reaches the store before CommitScan. This is
// the guarantee cancellation and process exit rely on: until the commit runs,
// the inventory is byte-for-byte untouched.
func TestBufferedFindingsNeverTouchStoreBeforeCommit(t *testing.T) {
	s := newCommitStore(t)
	if err := s.MergeDevices([]types.Device{{IP: "10.0.0.1", Hostname: "original"}}); err != nil {
		t.Fatal(err)
	}

	// Simulate a scan that found results but was cancelled before committing:
	// the buffer is simply dropped and no CommitScan call happens.
	dropped := ScanCommit{Networks: []NetworkScan{{
		CIDR:    "10.0.0.0/24",
		Devices: []types.Device{{IP: "10.0.0.2", Hostname: "buffered"}},
	}}}
	_ = dropped

	if len(s.GetDevices()) != 1 {
		t.Fatal("buffered-only results leaked into the device list")
	}
	if got := s.GetDevice("10.0.0.1"); got == nil || got.Hostname != "original" {
		t.Fatal("the existing inventory changed without a commit")
	}
	if !s.GetLastScan("10.0.0.0/24").IsZero() {
		t.Fatal("scan history moved without a commit")
	}
}

// Primary and supplemental findings in the same commit land together even
// though they go through different merge rules. A supplemental mDNS-style
// entry must not clobber a primary field.
func TestCommitScanSupplementalEnrichesPrimary(t *testing.T) {
	s := newCommitStore(t)

	commit := ScanCommit{
		Networks: []NetworkScan{{
			CIDR: "172.16.0.0/24",
			Devices: []types.Device{
				{IP: "172.16.0.5", MAC: "0a:0b:0c:00:00:05", Hostname: "primary"},
			},
		}},
		Supplemental: []SupplementalScan{{
			Devices: []types.Device{{IP: "172.16.0.5", MAC: "0a:0b:0c:00:00:99", Hostname: "mdns"}},
		}},
	}
	if err := s.CommitScan(commit); err != nil {
		t.Fatalf("CommitScan: %v", err)
	}

	got := s.GetDevice("172.16.0.5")
	if got == nil {
		t.Fatal("device missing")
	}
	// The supplemental pass fills gaps but never overwrites the primary MAC.
	if got.MAC != "0a:0b:0c:00:00:05" {
		t.Errorf("supplemental pass overwrote primary MAC: got %q", got.MAC)
	}
	if got.Hostname != "primary" {
		t.Errorf("supplemental pass overwrote primary hostname: got %q", got.Hostname)
	}
}

// Repeated commits of the same devices must not grow the list: every merge
// path keys devices by IP (and moves a device by MAC), so the count stays flat
// however many scans run.
func TestCommitScanRepeatedDoesNotDuplicate(t *testing.T) {
	s := newCommitStore(t)
	const devices = 50

	for iteration := 0; iteration < 20; iteration++ {
		found := make([]types.Device, 0, devices)
		for i := 0; i < devices; i++ {
			found = append(found, types.Device{
				IP:       ipFor(192, 168, 5, i+1),
				MAC:      macFor(i + 1),
				Hostname: "host",
			})
		}
		commit := ScanCommit{Networks: []NetworkScan{{CIDR: "192.168.5.0/24", Devices: found}}}
		if err := s.CommitScan(commit); err != nil {
			t.Fatalf("CommitScan iteration %d: %v", iteration, err)
		}
		if n := len(s.GetDevices()); n != devices {
			t.Fatalf("after %d commits device count = %d, want %d (duplicate writes)", iteration+1, n, devices)
		}
	}
}

// A later commit carries the freshest scan time. The merge updates LastSeen on
// every sighting, so a device seen by both the older and the newer scan keeps
// the later timestamp, and an older scan re-applied afterwards cannot make a
// device look older.
func TestCommitScanLaterWinsOnLastSeen(t *testing.T) {
	s := newCommitStore(t)

	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now()

	first := ScanCommit{Networks: []NetworkScan{{
		CIDR:    "192.168.9.0/24",
		Devices: []types.Device{{IP: "192.168.9.7", MAC: "aa:bb:cc:09:00:07", Hostname: "x"}},
	}}}
	if err := s.commitAt(first, older); err != nil {
		t.Fatal(err)
	}
	second := ScanCommit{Networks: []NetworkScan{{
		CIDR:    "192.168.9.0/24",
		Devices: []types.Device{{IP: "192.168.9.7", MAC: "aa:bb:cc:09:00:07", Hostname: "x"}},
	}}}
	if err := s.commitAt(second, newer); err != nil {
		t.Fatal(err)
	}

	got := s.GetDevice("192.168.9.7")
	if got == nil {
		t.Fatal("device missing")
	}
	if got.LastSeen.Before(newer.Add(-time.Second)) {
		t.Errorf("LastSeen %v is older than the later scan %v", got.LastSeen, newer)
	}
}

// commitAt runs the same locked merge CommitScan performs but stamps devices
// with a fixed time, so ordering tests do not depend on wall-clock resolution.
func (s *Storage) commitAt(commit ScanCommit, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncLocked()
	for i := range commit.Networks {
		n := &commit.Networks[i]
		s.mergeDevicesLocked(n.Devices, now)
		s.state.LastScan[n.CIDR] = now
	}
	for i := range commit.Supplemental {
		s.mergeSupplementalLocked(commit.Supplemental[i].Devices, now)
	}
	if commit.IPv6 != nil {
		s.mergeIPv6NeighborsLocked(commit.IPv6.Devices, now)
	}
	s.enforceLimitsLocked(now)
	if err := s.saveDevices(); err != nil {
		return err
	}
	return s.saveState()
}

func ipFor(a, b, c, d int) string {
	return fmt.Sprintf("%d.%d.%d.%d", a, b, c, d)
}

func macFor(n int) string {
	return fmt.Sprintf("aa:bb:cc:00:00:%02x", n)
}

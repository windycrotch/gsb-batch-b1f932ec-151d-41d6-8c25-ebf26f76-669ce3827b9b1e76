package transceivercollector

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/wobcom/go-ethtool/eeprom"
)

// InterfaceInfo identifies a network interface and the flags the kernel reports
// for it. It is the subset of net.Interface the collector needs to apply its
// loopback and administrative-down filters.
type InterfaceInfo struct {
	Name  string
	Flags net.Flags
}

// DriverInfo is the driver information a Source returns for one interface.
type DriverInfo struct {
	DriverName          string
	DriverVersion       string
	FirmwareVersion     string
	BusInfo             string
	ExpansionRomVersion string
}

// FeatureStatus describes one ethtool feature of an interface.
type FeatureStatus struct {
	Available bool
	Active    bool
}

// InterfaceData is everything one scrape needs from a single network
// interface. DriverInfo and Eeprom are optional: an interface with no
// readable transceiver still yields driver information.
type InterfaceData struct {
	Name       string
	DriverInfo *DriverInfo
	Eeprom     eeprom.EEPROM
	Features   map[string]FeatureStatus
}

// Source supplies the interface data for a scrape. A Source belongs to one
// scrape job: every method must honour ctx and return promptly once it is
// cancelled, and must release any resource it opened before returning.
//
// ReadInterface is called for every selected interface, possibly concurrently.
// Implementations must therefore be safe for concurrent use, and a failure for
// one interface must not affect the others.
type Source interface {
	Interfaces(ctx context.Context) ([]InterfaceInfo, error)
	ReadInterface(ctx context.Context, name string) (*InterfaceData, error)
}

// EthtoolSource reads interfaces through the kernel's ethtool ioctls. Those
// ioctls are only available on Linux; see readInterface in
// ethtool_read_linux.go and ethtool_read_other.go.
type EthtoolSource struct {
	collectFeatures bool
}

// errEthtoolUnavailable is returned by ReadInterface on platforms without the
// Linux ethtool ioctls.
var errEthtoolUnavailable = errors.New("ethtool reads are only supported on Linux")

// NewEthtoolSource returns a Source backed by ethtool. When collectFeatures is
// false the per-interface feature query is skipped entirely.
func NewEthtoolSource(collectFeatures bool) *EthtoolSource {
	return &EthtoolSource{collectFeatures: collectFeatures}
}

// Interfaces enumerates the host's network interfaces.
func (s *EthtoolSource) Interfaces(ctx context.Context) ([]InterfaceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("could not enumerate system's interfaces: %w", err)
	}
	out := make([]InterfaceInfo, 0, len(ifaces))
	for _, iface := range ifaces {
		out = append(out, InterfaceInfo{Name: iface.Name, Flags: iface.Flags})
	}
	return out, nil
}

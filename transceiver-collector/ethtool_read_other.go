//go:build !linux

package transceivercollector

import (
	"context"
	"fmt"
)

// ReadInterface reports that EEPROM reads need the Linux ethtool ioctls. The
// rest of the exporter (flags, HTTP servers, health endpoint) still builds and
// runs elsewhere, and the per-request failure path keeps /metrics at 200.
func (s *EthtoolSource) ReadInterface(_ context.Context, name string) (*InterfaceData, error) {
	return nil, fmt.Errorf("interface %s: %w", name, errEthtoolUnavailable)
}

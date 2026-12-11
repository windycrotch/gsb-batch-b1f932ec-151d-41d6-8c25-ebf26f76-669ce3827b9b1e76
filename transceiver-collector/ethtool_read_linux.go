//go:build linux

package transceivercollector

import (
	"context"
	"fmt"

	log "github.com/sirupsen/logrus"
	"github.com/wobcom/go-ethtool"
)

// ReadInterface opens a short-lived ethtool handle for one interface, reads its
// driver information and EEPROM, and closes the handle before returning. A
// handle per interface keeps the reads independent: one slow or failing NIC
// cannot block or poison the others.
func (s *EthtoolSource) ReadInterface(ctx context.Context, name string) (*InterfaceData, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tool, err := ethtool.NewEthtool()
	if err != nil {
		return nil, fmt.Errorf("could not instantiate ethtool: %w", err)
	}
	defer tool.Close()

	iface, err := tool.NewInterface(name, true)
	if err != nil {
		return nil, fmt.Errorf("error fetching information for interface %s: %w", name, err)
	}
	if iface == nil {
		return nil, fmt.Errorf("interface %s: no data returned by ethtool", name)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data := &InterfaceData{Name: name}
	if iface.DriverInfo != nil {
		data.DriverInfo = &DriverInfo{
			DriverName:          iface.DriverInfo.DriverName,
			DriverVersion:       iface.DriverInfo.DriverVersion,
			FirmwareVersion:     iface.DriverInfo.FirmwareVersion,
			BusInfo:             iface.DriverInfo.BusInfo,
			ExpansionRomVersion: iface.DriverInfo.ExpansionRomVersion,
		}
	}
	data.Eeprom = iface.Eeprom

	if s.collectFeatures {
		features, err := iface.GetFeatures()
		if err == nil {
			data.Features = make(map[string]FeatureStatus, len(features))
			for featureName, status := range features {
				data.Features[featureName] = FeatureStatus{Available: status.Available, Active: status.Active}
			}
		} else {
			log.Debugf("error fetching features for interface %s: %v", name, err)
		}
	}
	return data, nil
}

//go:build windows

package capability

import "github.com/PLN/winunitd/internal/protocol"

// Windows builds run the stop helper and apply unit Job Object limits on
// every endpoint. The system endpoint also starts lingering users' managers
// through S4U, with a manager for each level.
func platformWorkloadFeatures() []string {
	return []string{protocol.FeatureExecStop, protocol.FeatureJobLimits}
}

func platformSystemFeatures() []string {
	return []string{protocol.FeatureLingerS4U, protocol.FeatureUnitUserS4U, protocol.FeatureUnitUserSession, protocol.FeatureUserLevels}
}

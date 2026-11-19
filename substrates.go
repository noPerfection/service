package service

import (
	"fmt"

	"github.com/ahmetson/mushroom"
	osSubstrate "github.com/noPerfection/os/substrate"
)

var builtinSubstrates []mushroom.Substrate

func IsBuiltinSubstrate(substrateURL string) bool {
	for _, s := range builtinSubstrates {
		if s.MushroomURL() == substrateURL {
			return true
		}
	}
	return false
}

// RegisterBuiltinSubstrate registers a substrate used when loading topology config.
// Built-in substrates live in the service package, not topology.
func RegisterBuiltinSubstrate(substrate mushroom.Substrate) error {
	if substrate == nil {
		return fmt.Errorf("substrate is nil")
	}
	builtinSubstrates = append(builtinSubstrates, substrate)
	return nil
}

func substratesForTopology(extra ...mushroom.Substrate) []mushroom.Substrate {
	all := make([]mushroom.Substrate, 0, 1+len(builtinSubstrates)+len(extra))
	all = append(all, builtinSubstrates...)
	all = append(all, osSubstrate.New())
	all = append(all, extra...)
	return all
}

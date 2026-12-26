//go:build !linux && !windows

package sysmon

import "context"

func lookupPort(context.Context, int) (PortLookup, error) {
	return PortLookup{}, ErrPortUnsupported
}

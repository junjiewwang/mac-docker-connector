//go:build !linux

package dataplane

import "errors"

// newRawWire is nothing where there is no raw socket for it: the gateway is
// of Linux bridges. The connector runs on Linux; elsewhere this is a build.
func newRawWire(Interface) (wire, error) {
	return nil, errors.New("the bridge gateway is of Linux: no raw socket for it here")
}

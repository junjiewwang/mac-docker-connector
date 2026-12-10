//go:build !linux

package dataplane

// NewSystemEchoSocket: echo is relayed on Linux only, where the connector runs.
func NewSystemEchoSocket() (sock EchoSocket, name string, err error) {
	return nil, "", ErrNoEchoSocket
}

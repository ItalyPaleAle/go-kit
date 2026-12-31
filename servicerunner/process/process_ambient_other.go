//go:build !linux

package process

// Only Linux has ambient capabilities
func startWithoutAmbientCaps(start func() error) error {
	return start()
}

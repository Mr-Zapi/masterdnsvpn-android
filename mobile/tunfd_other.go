//go:build !linux

// ==============================================================================
// MasterDnsVPN - Android mobile binding
//
// Fallback fd validation for non-linux builds (desktop tests/CI). The Android
// library always uses tunfd_linux.go.
// ==============================================================================

package mobile

// validateTunFD is a no-op where the fd cannot be inspected portably.
func validateTunFD(fd int) error {
	_ = fd
	return nil
}

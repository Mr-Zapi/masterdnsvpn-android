//go:build linux

// ==============================================================================
// MasterDnsVPN - Android mobile binding
//
// TUN fd validation for platforms that expose fstat (Android matches linux
// build constraints, so this file is the one used by libgojni.so).
// ==============================================================================

package mobile

import (
	"fmt"
	"syscall"
)

// validateTunFD checks that the descriptor handed over by VpnService is still an
// open character device. tun2socks reports engine/device failures through
// log.Fatalf (os.Exit) rather than an error, so catching a stale fd here keeps
// the app process alive and returns a normal error to the Java caller.
func validateTunFD(fd int) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return fmt.Errorf("invalid tun fd %d: %w", fd, err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFCHR {
		return fmt.Errorf("tun fd %d is not a character device (mode=%#o)", fd, st.Mode)
	}
	return nil
}

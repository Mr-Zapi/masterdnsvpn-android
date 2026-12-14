// ==============================================================================
// MasterDnsVPN
// Author: MasterkinG32
// Github: https://github.com/masterking32
// Year: 2026
// ==============================================================================

package client

import "testing"

// A zero/negative MTU used to make fragmentPayload loop forever (it appended
// zero-length fragments). Guard against a regression that would hang the SOCKS
// or local-DNS data path.
func TestFragmentPayloadGuardsNonPositiveMTU(t *testing.T) {
	payload := []byte("hello world")

	for _, mtu := range []int{0, -1, -1024} {
		fragments := fragmentPayload(payload, mtu)
		if len(fragments) != 1 {
			t.Fatalf("mtu=%d: expected payload kept whole, got %d fragments", mtu, len(fragments))
		}
		if string(fragments[0]) != string(payload) {
			t.Fatalf("mtu=%d: payload was corrupted: %q", mtu, fragments[0])
		}
	}

	// Normal fragmentation still works.
	fragments := fragmentPayload([]byte("abcdef"), 4)
	if len(fragments) != 2 || string(fragments[0]) != "abcd" || string(fragments[1]) != "ef" {
		t.Fatalf("unexpected fragmentation: %q", fragments)
	}
}

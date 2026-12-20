package terangreal

import "net/netip"

// AllowOnlyForTest lets f connect to addr, where a test's stand-in server
// listens, and holds every other address to the real check.
func AllowOnlyForTest(f *FetchURL, addr netip.AddrPort) {
	f.allow = func(a netip.AddrPort) error {
		if a == addr {
			return nil
		}
		return checkAddr(a)
	}
}

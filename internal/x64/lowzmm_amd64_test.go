package x64

import "os"

// ROOMETTE_TEST_LOWZMM=1 has the tests translate AVX-512 as on a host
// without it (lowZMM), and =2 besides clear upper halves that a block
// knows nothing of (zeroUnknown).
func init() {
	switch os.Getenv("ROOMETTE_TEST_LOWZMM") {
	case "1":
		HostAVX512 = false
	case "2":
		HostAVX512, zeroUnknown = false, true
	}
}

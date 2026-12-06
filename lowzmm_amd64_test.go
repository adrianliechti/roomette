package roomette

import (
	"os"

	"github.com/adrianliechti/roomette/internal/x64"
)

// ROOMETTE_TEST_LOWZMM=1 has the guest tests translate AVX-512 as on a host
// without it.
func init() {
	if os.Getenv("ROOMETTE_TEST_LOWZMM") == "1" {
		x64.HostAVX512 = false
	}
}

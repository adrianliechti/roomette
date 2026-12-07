package roomette

import (
	"crypto/sha256"
	"crypto/x509"
	"unsafe"

	"golang.org/x/sys/windows"
)

// hostCertificates reads the ROOT stores of the user and of the machine,
// with those that group policy and the enterprise (Active Directory) fill,
// and leaves out what a Disallowed store holds.
func hostCertificates() ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	var errs error
	locations := []uint32{
		windows.CERT_SYSTEM_STORE_CURRENT_USER,
		windows.CERT_SYSTEM_STORE_CURRENT_USER_GROUP_POLICY,
		windows.CERT_SYSTEM_STORE_LOCAL_MACHINE,
		windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_GROUP_POLICY,
		windows.CERT_SYSTEM_STORE_LOCAL_MACHINE_ENTERPRISE,
	}
	disallowed := map[[32]byte]bool{}
	for _, l := range locations {
		raws, _ := certStore(l, "Disallowed")
		for _, raw := range raws {
			disallowed[sha256.Sum256(raw)] = true
		}
	}
	opened := false
	for _, l := range locations {
		raws, err := certStore(l, "ROOT")
		if err != nil {
			errs = err
			continue
		}
		opened = true
		for _, raw := range raws {
			if disallowed[sha256.Sum256(raw)] {
				continue
			}
			if c, err := x509.ParseCertificate(raw); err == nil {
				certs = append(certs, c)
			}
		}
	}
	if !opened {
		return nil, errs
	}
	return certs, nil
}

// certStore is the encoded certificates of a system store, such as ROOT, at
// a location: the user's, the machine's, or group policy's for either.
func certStore(location uint32, name string) ([][]byte, error) {
	n, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	store, err := windows.CertOpenStore(windows.CERT_STORE_PROV_SYSTEM_W, 0, 0,
		location|windows.CERT_STORE_READONLY_FLAG|windows.CERT_STORE_OPEN_EXISTING_FLAG, uintptr(unsafe.Pointer(n)))
	if err != nil {
		return nil, err
	}
	defer windows.CertCloseStore(store, 0)
	var raws [][]byte
	var ctx *windows.CertContext
	for {
		ctx, err = windows.CertEnumCertificatesInStore(store, ctx)
		if ctx == nil {
			return raws, nil
		}
		raws = append(raws, append([]byte(nil), unsafe.Slice(ctx.EncodedCert, ctx.Length)...))
	}
}

package roomette

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"time"
)

// HostCertificates returns the certificates that the host trusts to issue
// the certificates of TLS servers: its own and those that its administrator
// or a company added, such as the root that a proxy which inspects TLS
// signs with. They are for Config.Certificates.
//
//   - Linux and the BSDs: the files that Go's crypto/x509 reads, so
//     SSL_CERT_FILE and SSL_CERT_DIR where they are set.
//   - macOS: the system's roots, and the certificate authorities in the
//     System keychain and the user's login keychain that the system trusts
//     for TLS servers.
//   - Windows: the ROOT stores of the machine and of the user, with those
//     of group policy and of the enterprise, without the certificates in
//     a Disallowed store.
//
// Expired certificates are left out, and each certificate is there once.
func HostCertificates() ([]*x509.Certificate, error) {
	certs, err := hostCertificates()
	if err != nil {
		return nil, fmt.Errorf("the host's certificates: %w", err)
	}
	now := time.Now()
	return distinct(slices.DeleteFunc(certs, func(c *x509.Certificate) bool { return !now.Before(c.NotAfter) })), nil
}

// distinct is each certificate of certs once, in an order that depends on
// the certificates alone.
func distinct(certs []*x509.Certificate) []*x509.Certificate {
	type keyed struct {
		sum  [sha256.Size]byte
		cert *x509.Certificate
	}
	var all []keyed
	for _, c := range certs {
		if c != nil {
			all = append(all, keyed{sha256.Sum256(c.Raw), c})
		}
	}
	slices.SortFunc(all, func(a, b keyed) int { return bytes.Compare(a.sum[:], b.sum[:]) })
	all = slices.CompactFunc(all, func(a, b keyed) bool { return a.sum == b.sum })
	out := make([]*x509.Certificate, len(all))
	for i, k := range all {
		out[i] = k.cert
	}
	return out
}

// parseCertificates is the certificates of PEM data, skipping blocks of
// other types and certificates that crypto/x509 cannot parse: a store of the
// host may hold either.
func parseCertificates(data []byte) []*x509.Certificate {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return certs
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		if c, err := x509.ParseCertificate(block.Bytes); err == nil {
			certs = append(certs, c)
		}
	}
}

// certificateFiles are Config.Certificates as files of the initramfs, one
// certificate each, as PEM: kw/certificates/0000.crt and on, which the boot
// layer's rc adds to the distribution's trust store. The same certificates
// are the same files, in whatever order they come, so that rc sees a change
// only where there is one.
func certificateFiles(certs []*x509.Certificate) map[string][]byte {
	files := map[string][]byte{"kw/certificates/": nil}
	for n, c := range distinct(certs) {
		files[fmt.Sprintf("kw/certificates/%04d.crt", n)] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	return files
}

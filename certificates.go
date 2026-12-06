package roomette

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

// HostCertificates returns, as PEM, the certificates that the host trusts
// to issue the certificates of TLS servers: its own and those that its
// administrator or a company added, such as the root that a proxy which
// inspects TLS signs with. They are for Config.Certificates.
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
func HostCertificates() ([]byte, error) {
	certs, err := hostCertificates()
	if err != nil {
		return nil, fmt.Errorf("the host's certificates: %w", err)
	}
	return encodeCertificates(certs, time.Now()), nil
}

// encodeCertificates is certs as PEM, without those that expired before now
// and without repeats, in an order that depends on the certificates alone.
func encodeCertificates(certs []*x509.Certificate, now time.Time) []byte {
	unique := map[[32]byte][]byte{}
	for _, c := range certs {
		if now.Before(c.NotAfter) {
			unique[sha256.Sum256(c.Raw)] = c.Raw
		}
	}
	var out bytes.Buffer
	for _, sum := range slices.SortedFunc(maps.Keys(unique), func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) }) {
		pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: unique[sum]})
	}
	return out.Bytes()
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
// certificate each: kw/certificates/0000.crt and on, which the boot layer's
// rc adds to the distribution's trust store.
func certificateFiles(data []byte) (map[string][]byte, error) {
	files := map[string][]byte{"kw/certificates/": nil}
	for n := 0; ; n++ {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			if n == 0 {
				return nil, errors.New("Certificates holds no PEM certificate")
			}
			return files, nil
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("Certificates holds a PEM block of type %q, not a certificate", block.Type)
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, fmt.Errorf("Certificates' certificate %d: %w", n+1, err)
		}
		files[fmt.Sprintf("kw/certificates/%04d.crt", n)] = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})
	}
}

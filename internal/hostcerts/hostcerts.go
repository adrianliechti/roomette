// Package hostcerts reads the certificates that the host trusts to issue
// those of TLS servers. Each system has its own System.
package hostcerts

import (
	"crypto/x509"
	"encoding/pem"
)

// Parse is the certificates of PEM data, skipping blocks of
// other types and certificates that crypto/x509 cannot parse: a store of the
// host may hold either.
func Parse(data []byte) []*x509.Certificate {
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

//go:build !darwin && !windows

package roomette

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"strings"
)

// The bundles and directories that crypto/x509 reads on Linux and the BSDs,
// where SSL_CERT_FILE and SSL_CERT_DIR are not set. It reads the first
// bundle that it finds, and every directory.
var (
	certBundles = []string{
		"/etc/ssl/certs/ca-certificates.crt",                // Debian, Ubuntu, Gentoo, Arch, Alpine
		"/etc/pki/tls/certs/ca-bundle.crt",                  // Fedora, RHEL 6
		"/etc/ssl/ca-bundle.pem",                            // openSUSE
		"/etc/pki/tls/cacert.pem",                           // OpenELEC
		"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", // CentOS, RHEL 7
		"/usr/local/etc/ssl/cert.pem",                       // FreeBSD
		"/usr/local/share/certs/ca-root-nss.crt",            // DragonFly
		"/etc/openssl/certs/ca-certificates.crt",            // NetBSD
		"/etc/ssl/cert.pem",                                 // Alpine, OpenBSD
	}
	certDirectories = []string{
		"/etc/ssl/certs",     // SLES 10, SLES 11
		"/etc/pki/tls/certs", // Fedora, RHEL
		"/usr/local/share/certs",
		"/etc/openssl/certs",
	}
)

func hostCertificates() ([]*x509.Certificate, error) {
	var data []byte
	bundles := certBundles
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		bundles = []string{f}
	}
	for _, f := range bundles {
		if b, err := os.ReadFile(f); err == nil {
			data = append(data, b...)
			data = append(data, '\n')
			break
		}
	}
	dirs := certDirectories
	if d, ok := os.LookupEnv("SSL_CERT_DIR"); ok {
		dirs = strings.Split(d, ":")
	}
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if b, err := os.ReadFile(filepath.Join(d, e.Name())); err == nil {
				data = append(data, b...)
				data = append(data, '\n')
			}
		}
	}
	return parseCertificates(data), nil
}

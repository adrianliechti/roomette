package roomette

import (
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
)

// hostCertificates reads the keychains with security(1). The system's roots
// are trusted as they are. A certificate authority in the System or the
// login keychain counts where the system trusts it for TLS servers, which
// crypto/x509 asks the system when it has no roots of its own: its own trust
// settings or those of a certificate that it chains to.
func hostCertificates() ([]*x509.Certificate, error) {
	roots, err := keychain("/System/Library/Keychains/SystemRootCertificates.keychain")
	if err != nil {
		return nil, err
	}
	added := []string{"/Library/Keychains/System.keychain"}
	if home, err := os.UserHomeDir(); err == nil {
		added = append(added, filepath.Join(home, "Library/Keychains/login.keychain-db"))
	}
	for _, k := range added {
		certs, err := keychain(k)
		if err != nil {
			continue
		}
		for _, c := range certs {
			if c.IsCA && verifies(c) {
				roots = append(roots, c)
			}
		}
	}
	return roots, nil
}

func keychain(path string) ([]*x509.Certificate, error) {
	out, err := exec.Command("/usr/bin/security", "find-certificate", "-a", "-p", path).Output()
	if err != nil {
		return nil, err
	}
	return parseCertificates(out), nil
}

func verifies(c *x509.Certificate) bool {
	_, err := c.Verify(x509.VerifyOptions{KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err == nil
}

package roomette

import (
	"crypto/x509"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestDarwinCertificateTrust(t *testing.T) {
	notAfter := time.Now().AddDate(10, 0, 0)
	root := testCA(t, "System root", notAfter)
	corporate := testCA(t, "Corporate root without EKU", notAfter)
	if len(corporate.ExtKeyUsage) != 0 || len(corporate.UnknownExtKeyUsage) != 0 {
		t.Fatal("corporate root unexpectedly has an EKU")
	}
	settings := func(c *x509.Certificate, args ...string) map[string][]darwinPlistDict {
		t.Helper()
		dir := t.TempDir()
		cert, plist := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "trust.plist")
		if err := os.WriteFile(cert, pemOf(c), 0o600); err != nil {
			t.Fatal(err)
		}
		// -o writes the settings offline without installing the certificate or
		// changing this Mac's trust settings.
		args = append(append([]string{"add-trusted-cert"}, args...), "-o", plist, cert)
		if out, err := exec.Command("/usr/bin/security", args...).CombinedOutput(); err != nil {
			t.Fatalf("security: %v: %s", err, out)
		}
		data, err := os.ReadFile(plist)
		if err != nil {
			t.Fatal(err)
		}
		store, err := parseDarwinTrust(data)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	system := settings(root)
	sslDeny := settings(root, "-p", "ssl", "-r", "deny")
	globalDeny := settings(root, "-r", "deny")
	admin := settings(corporate, "-p", "ssl")
	smime := settings(corporate, "-p", "smime")
	hostOnly := settings(corporate, "-p", "ssl", "-s", "intranet.example")
	for _, tc := range []struct {
		name  string
		trust darwinTrust
		cert  *x509.Certificate
		want  bool
	}{
		{"system root", darwinTrust{system}, root, true},
		{"user never trust for TLS", darwinTrust{sslDeny, nil, system}, root, false},
		{"admin never trust", darwinTrust{nil, globalDeny, system}, root, false},
		{"corporate TLS issuer", darwinTrust{admin, system}, corporate, true},
		{"absent trust", darwinTrust{system}, corporate, false},
		{"S/MIME issuer", darwinTrust{smime, system}, corporate, false},
		{"host-scoped trust", darwinTrust{hostOnly, system}, corporate, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.trust.allows(tc.cert); got != tc.want {
				t.Errorf("trust for %s = %t, want %t", tc.cert.Subject, got, tc.want)
			}
		})
	}
}

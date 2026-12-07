package roomette

import (
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// hostCertificates reads certificates and trust settings with security(1).
// Trust settings apply to a CA as an issuer. Evaluating the CA itself as
// a TLS server would impose end-entity EKU and certificate lifetime rules.
func hostCertificates() ([]*x509.Certificate, error) {
	roots, err := keychain("/System/Library/Keychains/SystemRootCertificates.keychain")
	if err != nil {
		return nil, err
	}
	trust, err := darwinTrustSettings()
	if err != nil {
		return nil, err
	}
	paths := []string{"/Library/Keychains/System.keychain"}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, "Library/Keychains/login.keychain-db"))
	}
	for _, path := range paths {
		certs, _ := keychain(path)
		roots = append(roots, certs...)
	}
	return slices.DeleteFunc(roots, func(c *x509.Certificate) bool { return !trust.allows(c) }), nil
}

func keychain(path string) ([]*x509.Certificate, error) {
	out, err := exec.Command("/usr/bin/security", "find-certificate", "-a", "-p", path).Output()
	if err != nil {
		return nil, err
	}
	return parseCertificates(out), nil
}

type darwinTrust []map[string][]darwinPlistDict

func darwinTrustSettings() (darwinTrust, error) {
	dir, err := os.MkdirTemp("", "roomette-trust-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	// The user's settings take precedence over the administrator's, which
	// take precedence over the built-in settings.
	domains := [][]string{nil, {"-d"}, {"-s"}}
	trust := make(darwinTrust, len(domains))
	errs := make([]error, len(domains))
	var exports sync.WaitGroup
	for i, domain := range domains {
		exports.Go(func() {
			path := filepath.Join(dir, strconv.Itoa(i)+".plist")
			trust[i], errs[i] = exportDarwinTrust(path, domain)
		})
	}
	exports.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return trust, nil
}

func exportDarwinTrust(path string, domain []string) (map[string][]darwinPlistDict, error) {
	args := append([]string{"trust-settings-export"}, domain...)
	if out, err := exec.Command("/usr/bin/security", append(args, path)...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("security trust-settings-export %v: %w: %s", domain, err, bytes.TrimSpace(out))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseDarwinTrust(data)
}

func (t darwinTrust) allows(c *x509.Certificate) bool {
	if !c.IsCA || (c.KeyUsage != 0 && c.KeyUsage&x509.KeyUsageCertSign == 0) {
		return false
	}
	if len(c.ExtKeyUsage)+len(c.UnknownExtKeyUsage) != 0 &&
		!slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageAny) && !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth) {
		return false
	}
	// Apple indexes these records by the SHA-1 digest of the certificate.
	key := fmt.Sprintf("%X", sha1.Sum(c.Raw))
	for _, store := range t {
		rules, ok := store[key]
		if !ok {
			continue
		}
		selfSigned := bytes.Equal(c.RawSubject, c.RawIssuer) && c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) == nil
		if len(rules) == 0 && selfSigned {
			return true
		}
		allow := false
		for _, rule := range rules {
			// The exported SSL policy OID is 1.2.840.113635.100.1.3.
			// Older exports may have the OID without the policy name.
			policy := rule["kSecTrustSettingsPolicy"]
			name := rule["kSecTrustSettingsPolicyName"].Text
			if (policy.XMLName.Local != "" && strings.TrimSpace(policy.Text) != "KoZIhvdjZAED") || (name != "" && name != "sslServer") {
				continue
			}
			if usage, ok := rule["kSecTrustSettingsKeyUsage"]; ok {
				bits, err := strconv.ParseInt(usage.Text, 10, 64)
				if err != nil || bits&8 == 0 { // kSecTrustSettingsKeyUseSignCert
					continue
				}
			}
			result, ok := rule["kSecTrustSettingsResult"]
			if result.Text == "3" { // kSecTrustSettingsResultDeny
				return false
			}
			// A guest's CA bundle cannot express application or host constraints.
			_, app := rule["kSecTrustSettingsApplication"]
			_, host := rule["kSecTrustSettingsPolicyString"]
			if !app && !host && (selfSigned && (!ok || result.Text == "1") || !selfSigned && result.Text == "2") {
				allow = true
			}
		}
		if allow {
			return true
		}
	}
	return false
}

// Only the dictionary, array, and scalar values used by the trust export
// are needed here. encoding/xml preserves the order of each key and value.
type darwinPlistValue struct {
	XMLName xml.Name
	Text    string             `xml:",chardata"`
	Items   []darwinPlistValue `xml:",any"`
}

type darwinPlistDict map[string]darwinPlistValue

func (v darwinPlistValue) dict() (darwinPlistDict, error) {
	if v.XMLName.Local != "dict" || len(v.Items)%2 != 0 {
		return nil, fmt.Errorf("malformed trust settings dictionary")
	}
	d := make(darwinPlistDict, len(v.Items)/2)
	for i := 0; i < len(v.Items); i += 2 {
		if v.Items[i].XMLName.Local != "key" {
			return nil, fmt.Errorf("malformed trust settings key")
		}
		d[v.Items[i].Text] = v.Items[i+1]
	}
	return d, nil
}

func parseDarwinTrust(data []byte) (map[string][]darwinPlistDict, error) {
	var plist struct {
		XMLName xml.Name         `xml:"plist"`
		Value   darwinPlistValue `xml:",any"`
	}
	if err := xml.Unmarshal(data, &plist); err != nil {
		return nil, err
	}
	root, err := plist.Value.dict()
	if err != nil {
		return nil, err
	}
	if root["trustVersion"].Text != "1" {
		return nil, fmt.Errorf("unrecognized macOS certificate trust settings")
	}
	list, err := root["trustList"].dict()
	if err != nil {
		return nil, err
	}
	store := make(map[string][]darwinPlistDict, len(list))
	for key, entry := range list {
		fields, err := entry.dict()
		if err != nil {
			return nil, err
		}
		var rules []darwinPlistDict
		if settings, ok := fields["trustSettings"]; ok {
			if settings.XMLName.Local != "array" {
				return nil, fmt.Errorf("malformed certificate trust rules")
			}
			for _, item := range settings.Items {
				rule, err := item.dict()
				if err != nil {
					return nil, err
				}
				rules = append(rules, rule)
			}
		}
		store[key] = rules
	}
	return store, nil
}

package roomette

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/hostcerts"
)

// testCA is a self-signed certificate authority named name, valid until
// notAfter.
func testCA(t *testing.T, name string, notAfter time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pemOf(certs ...*x509.Certificate) []byte {
	var b bytes.Buffer
	for _, c := range certs {
		pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	return b.Bytes()
}

// Certificates are each there once, in an order of their own.
func TestDistinctCertificates(t *testing.T) {
	year := time.Now().AddDate(1, 0, 0)
	a, b := testCA(t, "a", year), testCA(t, "b", year)
	one, two := distinct([]*x509.Certificate{a, b, nil, a}), distinct([]*x509.Certificate{b, a})
	if len(one) != 2 || len(two) != 2 || !one[0].Equal(two[0]) || !one[1].Equal(two[1]) || one[0].Equal(one[1]) {
		t.Fatalf("got %d and %d certificates, want a and b in one order", len(one), len(two))
	}
}

// On Linux, the host's certificates are those that SSL_CERT_FILE and
// SSL_CERT_DIR name, as for crypto/x509, without the expired ones.
func TestHostCertificatesFromEnvironment(t *testing.T) {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		t.Skip("the host's store is not files")
	}
	dir := t.TempDir()
	year := time.Now().AddDate(1, 0, 0)
	a, b := testCA(t, "file", year), testCA(t, "dir", year)
	old := testCA(t, "old", time.Now().Add(-time.Minute))
	file := filepath.Join(dir, "bundle.pem")
	os.WriteFile(file, append([]byte("junk\n"), pemOf(a, old)...), 0o644)
	os.Mkdir(filepath.Join(dir, "certs"), 0o755)
	os.WriteFile(filepath.Join(dir, "certs", "b.pem"), pemOf(b, a), 0o644)
	t.Setenv("SSL_CERT_FILE", file)
	t.Setenv("SSL_CERT_DIR", filepath.Join(dir, "certs")+":"+filepath.Join(dir, "missing"))
	got, err := HostCertificates()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !(got[0].Equal(a) && got[1].Equal(b) || got[0].Equal(b) && got[1].Equal(a)) {
		t.Fatalf("got %d certificates, want the two that have not expired, each once", len(got))
	}
}

// Config.Certificates are files of the initramfs, the same ones in
// whatever order they come.
func TestCertificateFiles(t *testing.T) {
	year := time.Now().AddDate(1, 0, 0)
	a, b := testCA(t, "a", year), testCA(t, "b", year)
	files, again := certificateFiles([]*x509.Certificate{a, b}), certificateFiles([]*x509.Certificate{b, a, b})
	if len(files) != 3 || files["kw/certificates/"] != nil || len(again) != 3 {
		t.Fatalf("files: %q", files)
	}
	for name, data := range files {
		if !bytes.Equal(again[name], data) {
			t.Errorf("%s differs with the order of the certificates", name)
		}
	}
	if got := hostcerts.Parse(append(files["kw/certificates/0000.crt"], files["kw/certificates/0001.crt"]...)); len(got) != 2 {
		t.Errorf("the files hold %d certificates, want 2", len(got))
	}
}

// The boot layer's rc puts Config.Certificates in a distribution's trust
// store: at the end of its bundle where it has no program to update the
// store, else where the program finds them, and runs it. It does either
// when they changed or the image did, and undoes it without them. What
// else a bundle has stays, whatever its last line and wherever the user
// put it, and so does a bundle that cannot be written again.
func TestCertificatesInGuest(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	year := time.Now().AddDate(1, 0, 0)
	certs := []*x509.Certificate{testCA(t, "a", year), testCA(t, "b", year)}
	script := `#!/bin/busybox sh
export PATH=/bin
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t tmpfs tmpfs /run
mount -t tmpfs tmpfs /tmp
ln -s / /run/kw-lower
rc=/kw/layer/usr/lib/kw/rc
bundle=/etc/ssl/certs/ca-certificates.crt
mkdir -p /etc/ssl/certs
echo DISTRO-ROOTS > $bundle
$rc
echo "B1 $(grep -c 'BEGIN CERTIFICATE' $bundle) $(head -1 $bundle)"
cp $bundle /tmp/b1
$rc
cmp -s $bundle /tmp/b1 && echo B2 same
mkdir -p /kw/distro/etc/ssl/certs
echo NEWER-ROOTS > /kw/distro/etc/ssl/certs/ca-certificates.crt
echo 'loop image updated: 2' > /run/kw-overlay.note
$rc
echo "B4 $(grep -c 'BEGIN CERTIFICATE' $bundle) $(head -1 $bundle)"
rm /run/kw-overlay.note
mv /kw/certificates /kw/away
$rc
echo "B3 $(cat $bundle)"
mv /kw/away /kw/certificates
# A bundle whose last line has no end, a certificate that the user puts
# after the host's, and the host's taken out from between.
printf LAST-LINE > $bundle
$rc
echo "N1 $(grep -c '^LAST-LINE$' $bundle) $(grep -c '^# kw: the certificates of the host$' $bundle) $(grep -c 'BEGIN CERTIFICATE' $bundle)"
echo USER-CA >> $bundle
cp $bundle /tmp/n1
$rc
cmp -s $bundle /tmp/n1 && echo N2 same
mv /kw/certificates /kw/away
$rc
echo "N3 $(tr '\n' ' ' < $bundle)"
mv /kw/away /kw/certificates
# A file system too full to write the bundle again leaves it as it is.
mount -t tmpfs -o size=128k tmpfs /etc/ssl/certs
i=0
while [ $i -lt 800 ]; do
	echo "distro root $i 0123456789012345678901234567890123456789"
	i=$((i + 1))
done > $bundle
$rc
i=0
while [ $i -lt 60 ]; do
	printf '%1024s' x
	i=$((i + 1))
done > /etc/ssl/certs/fill 2> /dev/null
mv /kw/certificates /kw/away
$rc 2> /dev/null
echo "F1 $(grep -c '^distro root' $bundle) $(grep -c 'BEGIN CERTIFICATE' $bundle) $(ls /etc/ssl/certs | tr '\n' ' ')"
umount /etc/ssl/certs
mv /kw/away /kw/certificates
echo NEWER-ROOTS > $bundle
echo 13 > /etc/debian_version
mkdir -p /usr/sbin
printf '#!/bin/sh\necho ran >> /tmp/updates\n' > /usr/sbin/update-ca-certificates
chmod 755 /usr/sbin/update-ca-certificates
$rc
echo "T1 $(ls /usr/local/share/ca-certificates | tr '\n' ' ')$(wc -l < /tmp/updates)"
$rc
echo "T2 $(wc -l < /tmp/updates)"
echo 'loop image updated: 3' > /run/kw-overlay.note
$rc
echo "T4 $(wc -l < /tmp/updates)"
rm /run/kw-overlay.note
mv /kw/certificates /kw/away
$rc
echo "T3 $(ls /usr/local/share/ca-certificates | wc -l) $(wc -l < /tmp/updates) $(cat $bundle)"
exec /bin/busybox poweroff -f
`
	var console bytes.Buffer
	err := Run(ctx, Config{Kernel: Bundle, Console: &console, Certificates: certs,
		InitFiles: map[string][]byte{"init": []byte(script)}})
	out := strings.ReplaceAll(console.String(), "\r", "")
	for _, want := range []string{
		"B1 2 DISTRO-ROOTS\n", "B2 same\n", "B4 2 NEWER-ROOTS\n", "B3 NEWER-ROOTS\n",
		"N1 1 1 2\n", "N2 same\n", "N3 LAST-LINE USER-CA \n", "F1 800 2 ca-certificates.crt fill \n",
		"T1 roomette-0000.crt roomette-0001.crt 1\n", "T2 1\n", "T4 2\n", "T3 0 3 NEWER-ROOTS\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %q: %v\n%s", want, err, out)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
}

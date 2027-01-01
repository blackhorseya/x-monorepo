package postgres_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blackhorseya/x-monorepo/pkgs/platform/config"
	"github.com/blackhorseya/x-monorepo/pkgs/platform/postgres"
	"github.com/blackhorseya/x-monorepo/pkgs/platform/postgres/pgtest"
)

const (
	tlsCertName = "cert-name.invalid"
	tlsCertIP   = "10.9.8.7"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCert(t *testing.T, tmpl *x509.Certificate, parent *testCA) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	issuer, signer := tmpl, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	cert, key := newTestCert(t, &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tls-test-ca"},
		NotBefore:             time.Now().Add(-48 * time.Hour),
		NotAfter:              time.Now().Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, nil)
	return &testCA{cert: cert, key: key}
}

func (ca *testCA) file(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// leaf is a server certificate for tlsCertName and tlsCertIP, not for the
// 127.0.0.1 the tests dial unless change says so.
func (ca *testCA) leaf(t *testing.T, change func(*x509.Certificate)) tls.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: tlsCertName},
		DNSNames:     []string{tlsCertName},
		IPAddresses:  []net.IP{net.ParseIP(tlsCertIP)},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if change != nil {
		change(tmpl)
	}
	cert, key := newTestCert(t, tmpl, ca)
	return tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key}
}

// startTLSPostgres answers a Postgres SSLRequest, does the TLS handshake with
// cert, reads the startup message and hangs up. accepted stops the server, waits
// for every connection it took to be handled, and returns how many of them got
// a startup message, that is, how many times the client accepted cert.
func startTLSPostgres(t *testing.T, cert tls.Certificate) (addr string, accepted func() int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var handshakes atomic.Int32
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		if conn.SetDeadline(time.Now().Add(10*time.Second)) != nil {
			return
		}
		if _, err := io.ReadFull(conn, make([]byte, 8)); err != nil {
			return
		}
		if _, err := conn.Write([]byte{'S'}); err != nil {
			return
		}
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		var size [4]byte
		if _, err := io.ReadFull(tc, size[:]); err != nil {
			return
		}
		if n := int64(binary.BigEndian.Uint32(size[:])) - 4; n > 0 {
			if _, err := io.CopyN(io.Discard, tc, n); err != nil {
				return
			}
		}
		handshakes.Add(1)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	// fire-and-forget: joined through done in the cleanup below
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { serve(conn) })
		}
	}()
	stop := func() {
		_ = ln.Close()
		<-done
		wg.Wait()
	}
	t.Cleanup(stop)
	return ln.Addr().String(), func() int32 {
		stop()
		return handshakes.Load()
	}
}

// assertTLSServerError opens addr through NewDB and through migrate, with and
// without expect_target, and requires exactly the category kind from each.
func assertTLSServerError(t *testing.T, addr, query, kind string) {
	t.Helper()
	tel := pgtest.Telemetry(t)
	dsn := "postgres://leakyuser:" + secretMarker + "@" + addr + "/leakydb?connect_timeout=5&" + query

	for _, expectTarget := range []string{"", addr} {
		cfg := config.Postgres{URL: dsn, ExpectTarget: expectTarget}
		want := ": " + kind
		if expectTarget != "" {
			want += " to " + expectTarget
		}
		for entry, open := range map[string]func() error{
			"NewDB": func() error {
				_, err := pgtest.TryDB(t, cfg, tel)
				return err
			},
			"migrate": func() error { return postgres.Up(context.Background(), cfg, okMigration()) },
		} {
			err := open()
			if err == nil {
				t.Fatalf("%s = nil, want an error", entry)
			}
			if !strings.HasSuffix(err.Error(), want) {
				t.Errorf("%s, expect_target=%q: error = %q, want suffix %q", entry, expectTarget, err, want)
			}
			frags := []string{"leakyuser", secretMarker, "leakydb", tlsCertName, tlsCertIP, "tls-test-ca", "x509"}
			if expectTarget == "" {
				frags = append(frags, "127.0.0.1")
			}
			assertNoURLText(t, err, frags...)
			assertNoCertErrorType(t, err)
		}
	}
}

func assertNoCertErrorType(t *testing.T, err error) {
	t.Helper()
	var (
		host    x509.HostnameError
		invalid x509.CertificateInvalidError
		ext     x509.UnhandledCriticalExtension
		unknown x509.UnknownAuthorityError
		verify  *tls.CertificateVerificationError
	)
	if errors.As(err, &host) || errors.As(err, &invalid) || errors.As(err, &ext) ||
		errors.As(err, &unknown) || errors.As(err, &verify) {
		t.Fatalf("errors.As reaches a certificate error through %q", err)
	}
}

// verify-ca checks the chain in pgx's own callback, which returns x509 errors
// without crypto/tls's CertificateVerificationError around them.
func TestConnErrors_VerifyCACertificate(t *testing.T) {
	ca := newTestCA(t)
	query := url.Values{"sslmode": {"verify-ca"}, "sslrootcert": {ca.file(t)}}.Encode()

	for name, tc := range map[string]struct {
		change func(*x509.Certificate)
		kind   string
	}{
		"expired": {
			change: func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Hour) },
			kind:   "TLS handshake failed",
		},
		"unhandled critical extension": {
			change: func(c *x509.Certificate) {
				c.ExtraExtensions = []pkix.Extension{{Id: asn1.ObjectIdentifier{1, 2, 3, 4}, Critical: true, Value: []byte{5, 0}}}
			},
			kind: "TLS handshake failed",
		},
		// Control: an accepted certificate, then a server that hangs up.
		"valid": {kind: "connection failed"},
	} {
		t.Run(name, func(t *testing.T) {
			addr, accepted := startTLSPostgres(t, ca.leaf(t, tc.change))
			assertTLSServerError(t, addr, query, tc.kind)
			if tc.change == nil && accepted() == 0 {
				t.Fatal("the client never accepted the valid certificate")
			}
		})
	}
}

// Without sslrootcert, verify-ca uses the system roots and checks the host
// name too. The test CA is made the system root in a child process, because
// the roots are process-wide and can be replaced only once.
func TestConnErrors_VerifyCAHostName(t *testing.T) {
	const child = "POSTGRES_TLS_ROOTS_CHILD"
	if os.Getenv(child) == "" {
		deadline := time.Now().Add(time.Minute)
		if d, ok := t.Deadline(); ok && d.Add(-5*time.Second).Before(deadline) {
			deadline = d.Add(-5 * time.Second) // leave time to report
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		// The child's own limit ends it even if this process dies first.
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConnErrors_VerifyCAHostName$", "-test.v",
			"-test.timeout="+min(30*time.Second, time.Until(deadline)).String())
		home := t.TempDir() // no ~/.postgresql/root.crt
		cmd.Env = append(os.Environ(), child+"=1", "GODEBUG=x509usefallbackroots=1",
			"HOME="+home, "PGSSLROOTCERT=")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestConnErrors_VerifyCAHostName") {
			t.Fatalf("child: %v\n%s", err, out)
		}
		return
	}

	ca := newTestCA(t)
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	x509.SetFallbackRoots(roots)

	// An untrusted CA would be a TLS error too, so the control shows that the
	// same CA is trusted once the certificate names the host that is dialed.
	for name, tc := range map[string]struct {
		change  func(*x509.Certificate)
		kind    string
		trusted bool
	}{
		"other host": {kind: "TLS handshake failed"},
		"dialed host": {
			change:  func(c *x509.Certificate) { c.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")} },
			kind:    "connection failed",
			trusted: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			addr, accepted := startTLSPostgres(t, ca.leaf(t, tc.change))
			assertTLSServerError(t, addr, "sslmode=verify-ca", tc.kind)
			if n := accepted(); (n > 0) != tc.trusted {
				t.Fatalf("the client accepted the certificate %d times, want accepted = %v", n, tc.trusted)
			}
		})
	}
}

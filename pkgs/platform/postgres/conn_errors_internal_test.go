package postgres

import (
	"crypto/x509"
	"errors"
	"testing"
)

// The system roots failing to load cannot be staged through a real connection
// once they are cached, so this one is classified directly.
func TestRedactConnErr_SystemRootsError(t *testing.T) {
	err := redactConnErr(x509.SystemRootsError{Err: errors.New("unreadable")}, "")

	if got, want := err.Error(), "TLS handshake failed"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	var roots x509.SystemRootsError
	if errors.As(err, &roots) {
		t.Fatal("errors.As reaches the SystemRootsError")
	}
}

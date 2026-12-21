package signedreq

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadKeys(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadPrivateKeyFile(path)
	if err != nil || !got.Equal(priv) {
		t.Fatalf("LoadPrivateKeyFile = %v, %v", got, err)
	}

	pkix, _ := x509.MarshalPKIXPublicKey(pub)
	for name, s := range map[string]string{
		"pem":    string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pkix})),
		"base64": base64.StdEncoding.EncodeToString(pub),
	} {
		p, err := ParsePublicKey(s)
		if err != nil || !p.Equal(pub) {
			t.Errorf("%s: ParsePublicKey = %v, %v", name, p, err)
		}
	}

	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDer, _ := x509.MarshalPKCS8PrivateKey(ec)
	ecPath := filepath.Join(dir, "ec.pem")
	_ = os.WriteFile(ecPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDer}), 0o600)
	if _, err := LoadPrivateKeyFile(ecPath); err == nil {
		t.Error("an ECDSA key should be refused")
	}
	if _, err := ParsePublicKey(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Error("a short public key should be refused")
	}
	ecPub, _ := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if _, err := ParsePublicKey(string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: ecPub}))); err == nil {
		t.Error("an ECDSA public key should be refused")
	}
}

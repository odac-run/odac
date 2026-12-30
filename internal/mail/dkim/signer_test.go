package dkim

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"

	"odac/internal/mail/config"
)

func generateTestKey(t *testing.T, dir string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("key generation failed: %v", err)
	}

	keyPath := filepath.Join(dir, "test.key")
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
		t.Fatalf("write key failed: %v", err)
	}
	return keyPath
}

func TestSigner_Sign_WithDKIM(t *testing.T) {
	dir := t.TempDir()
	keyPath := generateTestKey(t, dir)

	cfg := config.Config{
		Domains: map[string]config.Domain{
			"example.com": {
				Cert: config.DomainCert{
					DKIM: &config.DKIMConfig{
						Private:  keyPath,
						Selector: "default",
					},
				},
			},
		},
	}

	signer := NewSigner(func() config.Config { return cfg })

	body := []byte("From: user@example.com\r\nTo: other@test.com\r\nSubject: Test\r\n\r\nHello World\r\n")
	signed, err := signer.Sign("user@example.com", body)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}

	// Signed message should contain DKIM-Signature header
	if !strings.Contains(string(signed), "DKIM-Signature") {
		t.Error("signed message should contain DKIM-Signature header")
	}

	// Should be larger than original (signature added)
	if len(signed) <= len(body) {
		t.Error("signed message should be larger than original")
	}
}

func TestSigner_Sign_NoDKIMConfig(t *testing.T) {
	cfg := config.Config{
		Domains: map[string]config.Domain{
			"example.com": {},
		},
	}

	signer := NewSigner(func() config.Config { return cfg })

	body := []byte("From: user@example.com\r\nTo: other@test.com\r\nSubject: Test\r\n\r\nHello\r\n")
	result, err := signer.Sign("user@example.com", body)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}

	// Without DKIM config, body should be returned unchanged
	if string(result) != string(body) {
		t.Error("without DKIM config, body should be unchanged")
	}
}

func TestSigner_Sign_SubdomainWalkup(t *testing.T) {
	dir := t.TempDir()
	keyPath := generateTestKey(t, dir)

	cfg := config.Config{
		Domains: map[string]config.Domain{
			"example.com": {
				Cert: config.DomainCert{
					DKIM: &config.DKIMConfig{
						Private:  keyPath,
						Selector: "default",
					},
				},
			},
		},
	}

	signer := NewSigner(func() config.Config { return cfg })

	// Sending from sub.example.com should walk up to example.com for DKIM
	body := []byte("From: user@sub.example.com\r\nTo: other@test.com\r\nSubject: Test\r\n\r\nHello\r\n")
	signed, err := signer.Sign("user@sub.example.com", body)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}

	if !strings.Contains(string(signed), "DKIM-Signature") {
		t.Error("subdomain walkup should find parent domain DKIM config")
	}
}

func TestSigner_ClearCache(t *testing.T) {
	dir := t.TempDir()
	keyPath := generateTestKey(t, dir)

	cfg := config.Config{
		Domains: map[string]config.Domain{
			"example.com": {
				Cert: config.DomainCert{
					DKIM: &config.DKIMConfig{
						Private:  keyPath,
						Selector: "default",
					},
				},
			},
		},
	}

	signer := NewSigner(func() config.Config { return cfg })

	// Sign once to populate cache
	body := []byte("From: user@example.com\r\nTo: other@test.com\r\nSubject: Test\r\n\r\nHello\r\n")
	signer.Sign("user@example.com", body)

	// Clear cache
	signer.ClearCache("example.com")

	// Should still work after cache clear (reloads key)
	signed, err := signer.Sign("user@example.com", body)
	if err != nil {
		t.Fatalf("Sign after cache clear failed: %v", err)
	}
	if !strings.Contains(string(signed), "DKIM-Signature") {
		t.Error("should sign after cache clear")
	}
}

func TestSigner_InvalidKeyPath(t *testing.T) {
	cfg := config.Config{
		Domains: map[string]config.Domain{
			"example.com": {
				Cert: config.DomainCert{
					DKIM: &config.DKIMConfig{
						Private:  "/nonexistent/path/key.pem",
						Selector: "default",
					},
				},
			},
		},
	}

	signer := NewSigner(func() config.Config { return cfg })

	body := []byte("From: user@example.com\r\nTo: other@test.com\r\nSubject: Test\r\n\r\nHello\r\n")
	result, err := signer.Sign("user@example.com", body)
	if err != nil {
		t.Fatalf("Sign should not error on invalid key: %v", err)
	}

	// Should return original body when key can't be loaded
	if string(result) != string(body) {
		t.Error("should return original body when key is invalid")
	}
}

// The unsubscribe fields are covered by the signature when the message has
// them, and stay free to be added on the way when it does not.
func TestSigner_Sign_ListUnsubscribe(t *testing.T) {
	keyPath := generateTestKey(t, t.TempDir())
	signer := NewSigner(func() config.Config {
		return config.Config{Domains: map[string]config.Domain{
			"example.com": {Cert: config.DomainCert{DKIM: &config.DKIMConfig{Private: keyPath, Selector: "default"}}},
		}}
	})
	key, err := signer.loadKey("example.com", keyPath)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	record := "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(spki)

	verify := func(msg string) (signed []string, err error) {
		t.Helper()
		res, err := dkim.VerifyWithOptions(bytes.NewReader([]byte(msg)), &dkim.VerifyOptions{
			LookupTXT: func(string) ([]string, error) { return []string{record}, nil },
		})
		if err != nil || len(res) != 1 {
			t.Fatalf("verify: %d signatures, %v", len(res), err)
		}
		return res[0].HeaderKeys, res[0].Err
	}
	sign := func(msg string) string {
		t.Helper()
		out, err := signer.Sign("user@example.com", []byte(msg))
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	count := func(keys []string, name string) (n int) {
		for _, k := range keys {
			if strings.EqualFold(k, name) {
				n++
			}
		}
		return n
	}

	const base = "From: user@example.com\r\nTo: other@test.com\r\nSubject: Test\r\n"
	const body = "\r\nList-Unsubscribe: a body line, not a header\r\n"
	const fields = "List-Unsubscribe:\r\n <https://example.com/u?token=1>\r\nlist-unsubscribe-post: List-Unsubscribe=One-Click\r\n"

	with := sign(base + fields + body)
	keys, err := verify(with)
	if err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
	for _, name := range []string{"List-Unsubscribe", "List-Unsubscribe-Post"} {
		if n := count(keys, name); n != 1 {
			t.Errorf("%s signed %d times, want 1 (h=%v)", name, n, keys)
		}
	}
	if _, err := verify(strings.Replace(with, "token=1", "token=2", 1)); err == nil {
		t.Error("a changed unsubscribe link still verifies")
	}

	without := sign(base + body)
	keys, err = verify(without)
	if err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
	if count(keys, "List-Unsubscribe")+count(keys, "List-Unsubscribe-Post") != 0 {
		t.Errorf("absent fields are signed: h=%v", keys)
	}
	if _, err := verify(strings.Replace(without, "Subject: Test\r\n", "Subject: Test\r\n"+fields, 1)); err != nil {
		t.Errorf("a list adding its unsubscribe fields breaks the signature: %v", err)
	}
}

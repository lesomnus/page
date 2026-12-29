// Package doortest signs assertions for the verifier and serving tests.
package doortest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const (
	Issuer  = "https://door.example.com"
	Tenant  = "12345678-1234-4234-b234-123456789abc"
	Subject = "aaaaaaaa-0000-4000-b000-0123456789ab"
)

func Claims(at time.Time) map[string]any {
	return map[string]any{
		"iss": Issuer, "aud": "page-app", "sub": Subject, "tenant_id": Tenant,
		"host": "app.example.com", "method": "GET", "iat": at.Unix(), "exp": at.Unix() + 30,
	}
}

type Key struct {
	private *ecdsa.PrivateKey
	Public  jose.JSONWebKey
}

func New(t testing.TB) Key {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub := jose.JSONWebKey{Key: &private.PublicKey, Use: "sig", Algorithm: "ES256"}
	digest, err := pub.Thumbprint(crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	pub.KeyID = base64.RawURLEncoding.EncodeToString(digest)
	return Key{private: private, Public: pub}
}

func (k Key) Sign(t testing.TB, claims any) string {
	t.Helper()
	header := (&jose.SignerOptions{}).WithType("door-assertion+jwt").WithHeader("kid", k.Public.KeyID)
	body, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return k.SignRaw(t, header, body)
}

func (k Key) SignRaw(t testing.TB, opts *jose.SignerOptions, body []byte) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: k.private}, opts)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signer.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	token, err := signed.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

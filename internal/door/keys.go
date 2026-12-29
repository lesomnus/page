package door

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
)

const (
	maxKeys     = 16
	maxKeyBytes = 64 << 10
	keyAge      = 30 * time.Second
	retry       = 5 * time.Second
)

type keySet struct {
	url    string
	client *http.Client

	mu             sync.Mutex
	keys           map[string]*ecdsa.PublicKey
	fetched, tried time.Time
	failed         bool
	loading        chan struct{}
}

// Coalesce refreshes across requests, including requests for unknown IDs.
// Even a known key must be refreshed at keyAge. A failed refresh cannot
// extend the trust window for a retired key.
func (k *keySet) get(ctx context.Context, kid string, now func() time.Time) (*ecdsa.PublicKey, error) {
	k.mu.Lock()
	at := now()
	if key := k.keys[kid]; key != nil && at.Sub(k.fetched) < keyAge {
		k.mu.Unlock()
		return key, nil
	}
	done := k.loading
	if done == nil && at.Sub(k.tried) >= retry {
		done = make(chan struct{})
		k.loading, k.tried = done, at
		go k.refresh(now, done)
	}
	k.mu.Unlock()
	if done != nil {
		select {
		case <-ctx.Done():
			return nil, ErrUnavailable
		case <-done:
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if now().Sub(k.fetched) >= keyAge || k.failed {
		return nil, ErrUnavailable
	}
	if key := k.keys[kid]; key != nil {
		return key, nil
	}
	return nil, ErrInvalid
}

func (k *keySet) refresh(now func() time.Time, done chan struct{}) {
	keys := k.download()
	k.mu.Lock()
	if keys != nil {
		k.keys, k.fetched = keys, now()
	}
	k.failed, k.loading = keys == nil, nil
	k.mu.Unlock()
	close(done)
}

func (k *keySet) download() map[string]*ecdsa.PublicKey {
	req, err := http.NewRequest(http.MethodGet, k.url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/jwk-set+json, application/json")
	resp, err := k.client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyBytes+1))
	if err != nil || len(body) > maxKeyBytes {
		return nil
	}
	return parseKeys(body)
}

func validKeyID(id string) bool {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(id)
	return err == nil && len(id) == base64.RawURLEncoding.EncodedLen(sha256.Size) && len(raw) == sha256.Size
}

// This is Door's dedicated key set. Reject the whole update if any entry
// falls outside its public signing key profile or repeats another key.
func parseKeys(body []byte) map[string]*ecdsa.PublicKey {
	var set struct {
		Keys []jsontext.Value `json:"keys"`
	}
	strict := json.RejectUnknownMembers(true)
	if json.Unmarshal(body, &set, strict) != nil || len(set.Keys) == 0 || len(set.Keys) > maxKeys {
		return nil
	}
	keys := make(map[string]*ecdsa.PublicKey, len(set.Keys))
	for _, raw := range set.Keys {
		var entry struct {
			Kty   string `json:"kty"`
			Curve string `json:"crv"`
			X     string `json:"x"`
			Y     string `json:"y"`
			Alg   string `json:"alg"`
			Use   string `json:"use"`
			ID    string `json:"kid"`
		}
		if json.Unmarshal(raw, &entry, strict) != nil || entry.Kty != "EC" || entry.Curve != "P-256" ||
			entry.Alg != string(jose.ES256) || entry.Use != "sig" || keys[entry.ID] != nil {
			return nil
		}
		var jwk jose.JSONWebKey
		if jwk.UnmarshalJSON(raw) != nil {
			return nil
		}
		key, ok := jwk.Key.(*ecdsa.PublicKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil
		}
		hash, err := jwk.Thumbprint(crypto.SHA256)
		if err != nil || base64.RawURLEncoding.EncodeToString(hash) != entry.ID {
			return nil
		}
		keys[entry.ID] = key
	}
	return keys
}

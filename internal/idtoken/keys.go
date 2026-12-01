package idtoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// keySet holds one issuer's keys. go-oidc's verifier is given it, so page
// decides when keys are fetched: never for a token whose kid is held, at most
// once an interval for a kid that is not, and again in the background once the
// held keys are older than maxAge.
type keySet struct {
	url      string
	client   *http.Client
	now      func() time.Time
	interval time.Duration // between fetches
	maxAge   time.Duration // of held keys before a background refresh
	checks   *atomic.Int64

	mu        sync.Mutex
	keys      []jose.JSONWebKey
	fetchedAt time.Time // last fetch that succeeded
	triedAt   time.Time // last fetch begun
	lastErr   error     // of the last fetch that ended
	inflight  chan struct{}
}

// outcome carries the key set's verdict past go-oidc, which turns a key
// set's error into text.
type outcome struct{ err error }

type outcomeKey struct{}

var errNoKey = errors.New("no key of the token's kid is held")

var supportedAlgs = []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.ES256, jose.ES384, jose.ES512, jose.PS256, jose.PS384, jose.PS512, jose.EdDSA}

// VerifySignature implements go-oidc's KeySet.
func (k *keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	k.checks.Add(1)
	payload, err := k.verify(ctx, jwt)
	if err != nil {
		if o, ok := ctx.Value(outcomeKey{}).(*outcome); ok {
			o.err = err
		}
	}
	return payload, err
}

func (k *keySet) verify(ctx context.Context, jwt string) ([]byte, error) {
	jws, err := jose.ParseSigned(jwt, supportedAlgs)
	if err != nil || len(jws.Signatures) != 1 {
		return nil, fmt.Errorf("%w: malformed signature", ErrInvalid)
	}
	kid := jws.Signatures[0].Header.KeyID
	candidates := k.held(kid)
	if len(candidates) == 0 {
		k.fetch(ctx, true)
		candidates = k.held(kid)
	}
	if len(candidates) == 0 {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.lastErr != nil {
			// The keys could not be had: say so, rather than call the token bad.
			return nil, fmt.Errorf("%w: keys: %v", ErrUnavailable, k.lastErr)
		}
		return nil, fmt.Errorf("%w: %v", ErrInvalid, errNoKey)
	}
	for _, key := range candidates {
		if payload, err := jws.Verify(&key); err == nil {
			return payload, nil
		}
	}
	return nil, fmt.Errorf("%w: bad signature", ErrInvalid)
}

// held returns the held keys a token of kid may be signed with, and starts a
// background refresh when they are older than maxAge.
func (k *keySet) held(kid string) []jose.JSONWebKey {
	k.mu.Lock()
	var out []jose.JSONWebKey
	for _, key := range k.keys {
		if kid == "" || key.KeyID == kid {
			out = append(out, key)
		}
	}
	stale := !k.fetchedAt.IsZero() && k.now().Sub(k.fetchedAt) >= k.maxAge
	k.mu.Unlock()
	if len(out) > 0 && stale {
		k.fetch(context.Background(), false)
	}
	return out
}

// fetch begins a fetch unless one is running or the last began less than an
// interval ago; simultaneous callers share one. With wait it returns when the
// running fetch ends or ctx does.
func (k *keySet) fetch(ctx context.Context, wait bool) {
	k.mu.Lock()
	ch := k.inflight
	if ch == nil {
		if !k.triedAt.IsZero() && k.now().Sub(k.triedAt) < k.interval {
			k.mu.Unlock()
			return
		}
		ch = make(chan struct{})
		k.inflight, k.triedAt = ch, k.now()
		go k.run(ch)
	}
	k.mu.Unlock()
	if wait {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
}

func (k *keySet) run(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	keys, err := k.download(ctx)
	k.mu.Lock()
	if err == nil {
		k.keys, k.fetchedAt = keys, k.now()
	}
	k.lastErr, k.inflight = err, nil
	k.mu.Unlock()
	close(done)
}

func (k *keySet) download(ctx context.Context) ([]jose.JSONWebKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("keys: %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var raw struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("keys: %v", err)
	}
	var keys []jose.JSONWebKey
	for _, r := range raw.Keys {
		var key jose.JSONWebKey
		// A key of a type go-jose does not know is skipped, not fatal.
		if json.Unmarshal(r, &key) != nil || !key.Valid() || !key.IsPublic() || key.Use == "enc" {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, errors.New("keys: none usable for signatures")
	}
	return keys, nil
}

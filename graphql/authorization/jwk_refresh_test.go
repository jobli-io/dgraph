/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package authorization

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// keyServer is a signer's JWKS URL: the keys it publishes, how long they may be kept,
// and whether it is answering.
type keyServer struct {
	mu      sync.Mutex
	keys    map[string]*rsa.PrivateKey // published
	maxAge  int
	down    bool
	empty   bool
	fetches atomic.Int64
	srv     *httptest.Server
}

func newKeyServer(t *testing.T) *keyServer {
	ks := &keyServer{keys: map[string]*rsa.PrivateKey{}, maxAge: 300}
	ks.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ks.fetches.Add(1)
		ks.mu.Lock()
		defer ks.mu.Unlock()
		if ks.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		set := jose.JSONWebKeySet{}
		if !ks.empty {
			for kid, k := range ks.keys {
				set.Keys = append(set.Keys, jose.JSONWebKey{Key: &k.PublicKey, KeyID: kid, Algorithm: "RS256", Use: "sig"})
			}
		}
		w.Header().Set("Cache-Control", fmt.Sprintf("public, max-age=%d", ks.maxAge))
		_ = json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(ks.srv.Close)
	return ks
}

func (ks *keyServer) publish(t *testing.T, kid string) *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	ks.mu.Lock()
	ks.keys[kid] = k
	ks.mu.Unlock()
	return k
}

func signedWith(t *testing.T, k *rsa.PrivateKey, kid string) string {
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": "u1", "ws": "acme", "aud": []string{"aud1"}, "exp": time.Now().Add(time.Hour).Unix()})
	tok.Header["kid"] = kid
	s, err := tok.SignedString(k)
	require.NoError(t, err)
	return s
}

func metaFor(t *testing.T, ks *keyServer) *AuthMeta {
	meta, err := ParseAuthMeta(fmt.Sprintf(
		`# Dgraph.Authorization {"Header":"X-Auth-Token","Namespace":"https://jobli.test/claims","JWKUrl":%q,"Audience":["aud1"]}`, ks.srv.URL))
	require.NoError(t, err)
	meta.InitHttpClient()
	require.NoError(t, meta.FetchJWKs())
	return meta
}

func expire(meta *AuthMeta) {
	jwkLock.Lock()
	meta.expiryTime[0] = time.Now().Add(-time.Second)
	jwkLock.Unlock()
}

func TestAKeyTheSignerHasJustBegunToUseIsLearned(t *testing.T) {
	ks := newKeyServer(t)
	first := ks.publish(t, "k1")
	meta := metaFor(t, ks)

	_, err := meta.validateJWTCustomClaims(signedWith(t, first, "k1"))
	require.NoError(t, err)
	require.EqualValues(t, 1, ks.fetches.Load(), "the keys are kept, not fetched for each token")

	// the signer adds a key and signs with it before the set held has run out
	second := ks.publish(t, "k2")
	_, err = meta.validateJWTCustomClaims(signedWith(t, second, "k2"))
	require.NoError(t, err, "the set is fetched once more for a key it does not hold")
	require.EqualValues(t, 2, ks.fetches.Load())

	// a token that names a key nobody published does not have the set fetched each time
	stranger, _ := rsa.GenerateKey(rand.Reader, 2048)
	for range 5 {
		_, err = meta.validateJWTCustomClaims(signedWith(t, stranger, "k9"))
		require.Error(t, err)
	}
	require.EqualValues(t, 2, ks.fetches.Load(), "at most once in a while")

	// a token signed by another key under a published name is refused
	_, err = meta.validateJWTCustomClaims(signedWith(t, stranger, "k1"))
	require.Error(t, err)
}

func TestKeysHeldAreKeptWhileTheirUrlIsDown(t *testing.T) {
	ks := newKeyServer(t)
	k := ks.publish(t, "k1")
	meta := metaFor(t, ks)
	token := signedWith(t, k, "k1")

	ks.mu.Lock()
	ks.down = true
	ks.mu.Unlock()
	expire(meta)

	began := time.Now()
	_, err := meta.validateJWTCustomClaims(token)
	require.NoError(t, err, "a token the keys held verify is no less valid because the URL is down")
	require.Less(t, time.Since(began), 5*time.Second, "and the request does not wait on retries")
	fetched := ks.fetches.Load()
	for range 5 {
		_, err = meta.validateJWTCustomClaims(token)
		require.NoError(t, err)
	}
	require.Equal(t, fetched, ks.fetches.Load(), "nor does every request try the URL again")

	// an answer with no keys is not taken for a key set either
	ks.mu.Lock()
	ks.down, ks.empty = false, true
	ks.mu.Unlock()
	expire(meta)
	_, err = meta.validateJWTCustomClaims(token)
	require.NoError(t, err)

	// back: the set is fetched and believed again for as long as it says
	ks.mu.Lock()
	ks.empty = false
	ks.mu.Unlock()
	expire(meta)
	_, err = meta.validateJWTCustomClaims(token)
	require.NoError(t, err)
	require.False(t, meta.isExpired(0))
}

func TestManyRequestsAtOnceWhileTheKeysAreReplaced(t *testing.T) {
	ks := newKeyServer(t)
	k := ks.publish(t, "k1")
	meta := metaFor(t, ks)
	token := signedWith(t, k, "k1")
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%8 == 0 {
				expire(meta)
			}
			_, err := meta.validateJWTCustomClaims(token)
			require.NoError(t, err)
		}()
	}
	wg.Wait()
}

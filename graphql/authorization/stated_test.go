/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package authorization

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func unsigned(t *testing.T, claims map[string]interface{}) string {
	enc := func(v interface{}) string {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "none", "typ": "JWT"}) + "." + enc(claims) + "."
}

func statedMeta(t *testing.T) *AuthMeta {
	meta, err := Parse(`# Dgraph.Authorization {"VerificationKey":"secret","Header":"X-Auth","Namespace":"https://x/claims","Algo":"HS256","Audience":["aud1"]}`)
	require.NoError(t, err)
	return meta
}

func TestAnUnsignedTokenIsReadOnlyOnceItWasStated(t *testing.T) {
	meta := statedMeta(t)
	token := unsigned(t, map[string]interface{}{"sub": "u1", "azp": "the-system", "ws": "acme",
		"aud": []string{"aud1"}, "exp": time.Now().Add(time.Hour).Unix()})
	require.True(t, IsUnsigned(token))

	// nobody stated it: it is rejected, as an unsigned token always was
	_, err := meta.validateJWTCustomClaims(token)
	require.ErrorContains(t, err, "unsigned")

	// a caller who may state claims presented it: its claims are read
	AcceptStatedToken(token, time.Now().Add(time.Minute))
	claims, err := meta.validateJWTCustomClaims(token)
	require.NoError(t, err)
	require.Equal(t, "u1", claims.AuthVariables["sub"])
	require.Equal(t, "the-system", claims.AuthVariables["azp"])
	require.Equal(t, "acme", claims.AuthVariables["ws"])

	// and not after the time it was accepted for
	AcceptStatedToken(token, time.Now().Add(-time.Second))
	_, err = meta.validateJWTCustomClaims(token)
	require.ErrorContains(t, err, "unsigned")
}

func TestStatedClaimsAreStillCheckedForExpiryAndAudience(t *testing.T) {
	meta := statedMeta(t)
	old := unsigned(t, map[string]interface{}{"sub": "u1", "aud": []string{"aud1"}, "exp": time.Now().Add(-time.Hour).Unix()})
	AcceptStatedToken(old, time.Now().Add(time.Minute))
	_, err := meta.validateJWTCustomClaims(old)
	require.ErrorContains(t, err, "expired")

	other := unsigned(t, map[string]interface{}{"sub": "u1", "aud": []string{"somebody-else"}, "exp": time.Now().Add(time.Hour).Unix()})
	AcceptStatedToken(other, time.Now().Add(time.Minute))
	_, err = meta.validateJWTCustomClaims(other)
	require.Error(t, err)
}

func TestASignedTokenIsNotTakenForAStatedOne(t *testing.T) {
	require.False(t, IsUnsigned("eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.x"))
	require.False(t, IsUnsigned("not-a-token"))
	require.False(t, IsUnsigned(""))
	// accepting a signed token as stated changes nothing: it is verified by its signature
	meta := statedMeta(t)
	signed := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1MSJ9.bad-signature"
	AcceptStatedToken(signed, time.Now().Add(time.Minute))
	_, err := meta.validateJWTCustomClaims(signed)
	require.Error(t, err)
}

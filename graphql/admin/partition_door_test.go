/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package admin

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
)

// A service that states claims acts as itself when the subject is its own client, or
// none; with any other subject it acts for a person, who is held to the tenant's Trash.
func TestStatedClaimsOfAPerson(t *testing.T) {
	claims := func(sub string, vars map[string]interface{}) *authorization.CustomClaims {
		return &authorization.CustomClaims{AuthVariables: vars, RegisteredClaims: jwt.RegisteredClaims{Subject: sub}}
	}
	require.False(t, statedForAPerson(claims("svc", map[string]interface{}{"azp": "svc"})))
	require.False(t, statedForAPerson(claims("", map[string]interface{}{"azp": "svc"})))
	require.False(t, statedForAPerson(claims("", map[string]interface{}{"azp": "svc", "sub": "svc"})))
	require.True(t, statedForAPerson(claims("person-1", map[string]interface{}{"azp": "svc"})))
	require.True(t, statedForAPerson(claims("", map[string]interface{}{"azp": "svc", "sub": "person-1"})))
	// no client named: a subject is a person
	require.True(t, statedForAPerson(claims("person-1", map[string]interface{}{})))
}

// A token is base64url and dots. One with any other byte is refused before it is looked
// up: the verifier skips such bytes, so each spelling of one signed token would be a new
// entry in what the door remembers.
func TestATokenWithOtherBytesIsRefused(t *testing.T) {
	with := func(token string) context.Context {
		return metadata.NewIncomingContext(context.Background(), metadata.Pairs(tenantJwtMdKey, token))
	}
	for _, good := range []string{"aaa.bbb.ccc", "Bearer aaa.bbb-_c", "bearer AAA.b.c"} {
		got, err := presentedToken(with(good))
		require.NoError(t, err, good)
		require.Equal(t, good, got)
	}
	for _, bad := range []string{"aaa.bbb.ccc\n", "aaa.b\r\nbb.ccc", "aaa.bbb.cc c", "aaa.bbb.ccc=", "Bearer  aaa.bbb.ccc"} {
		_, err := presentedToken(with(bad))
		require.EqualError(t, err, "the auth token is not well formed", "%q", bad)
	}
}

// A caller the door does not let in is told the same whatever the reason, so that a
// token naming a workspace its bearer is not in learns nothing about it.
func TestTheDoorGivesOneRefusal(t *testing.T) {
	said := refusal("acme").Error()
	for _, why := range []string{"no namespace is registered under the name", "its removal has been asked for",
		"the caller holds nothing in it"} {
		require.Equal(t, said, refusedFor("acme", why).Error())
		require.NotContains(t, said, why)
	}
	// a member is told what a member may know
	require.NotEqual(t, said, trashRefusal("acme").Error())
}

// What is worked out while a namespace is being forgotten is not kept: it may be of
// what was there before.
func TestNothingIsPutBackAfterAForget(t *testing.T) {
	r := &jwtTenantResolver{dir: map[string]dirEntry{}, tokens: map[string]tokenEntry{}, dirTTL: time.Minute}
	r.dir["acme"] = dirEntry{ns: 7, found: true, until: time.Now().Add(time.Minute)}
	r.tokens["t"] = tokenEntry{ns: 7, until: time.Now().Add(time.Minute)}
	before := r.forgets
	r.forget(7)
	require.Empty(t, r.dir)
	require.Empty(t, r.tokens)
	require.Equal(t, before+1, r.forgets)
}

// A tenant may be named by the ID of its record: 0x and hex digits, and nothing else is
// read as one.
func TestATenantNamedByID(t *testing.T) {
	for v, want := range map[string]uint64{"0x26e943": 0x26e943, "0X1f": 0x1f, "0x1": 1} {
		id, ok := tenantIDOf(v)
		require.True(t, ok, v)
		require.Equal(t, want, id)
	}
	for _, v := range []string{"", "0x", "0x0", "dc98a028", "26e943", "0xzz", "*", "0x1 ", " 0x1"} {
		_, ok := tenantIDOf(v)
		require.False(t, ok, "%q", v)
	}
	require.Contains(t, errOtherTenant("b", "a").Error(), `the operation names "b", and the token it came with is for "a"`)
}

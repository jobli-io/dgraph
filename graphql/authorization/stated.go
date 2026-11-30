/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package authorization

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/pkg/errors"
)

// SPIKE: claims a trusted service states, in place of a token the gateway signed.
//
// A deployment's own service (Jobli's lambda) sometimes has to act as the system: to
// write a tenant's first records, which nobody is yet permitted to write, under the
// rules that ask "is this the system client, for this user, in this tenant". Those
// rules read claims. The service used to produce them by signing a token with the
// gateway's key, which made it able to pass for any user to anyone, and left no trace
// of having done so.
//
// It now says who it is and states the claims. Who it is: an ACL user, a guardian of
// the root namespace, by its own access token. The claims: a token in the usual place
// and the usual shape, but unsigned (alg "none"). The tenant resolver takes an unsigned
// token from such a caller and from nobody else (graphql/admin), and records here that
// it did, so that this request, and what the engine asks on its behalf while serving
// it, reads the stated claims where it would have verified a signature.
//
// An unsigned token nobody stated is rejected, as it always was.

var stated sync.Map // sha256 of an unsigned token -> time.Time until which it is accepted

// IsUnsigned reports whether a token is one that carries no signature: alg "none".
func IsUnsigned(token string) bool {
	head, _, ok := strings.Cut(token, ".")
	if !ok {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(head, "="))
	if err != nil {
		return false
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return false
	}
	return strings.EqualFold(h.Alg, "none")
}

func statedKey(token string) [sha256.Size]byte { return sha256.Sum256([]byte(token)) }

// AcceptStatedToken records that an unsigned token was presented by a caller who may
// state claims, so its claims are read until the time given. Only the tenant resolver
// calls it, after it has verified the caller.
func AcceptStatedToken(token string, until time.Time) {
	stated.Store(statedKey(token), until)
	sweepStated(time.Now())
}

// statedSwept is when the lapsed entries were last removed (unix nanoseconds). A token
// that is stated once and never read again would otherwise stay for the life of the
// process: each request of a service acting as the system states a new one.
var statedSwept atomic.Int64

const statedSweepEvery = time.Minute

func sweepStated(now time.Time) {
	last := statedSwept.Load()
	if now.UnixNano()-last < int64(statedSweepEvery) || !statedSwept.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	stated.Range(func(k, v any) bool {
		if now.After(v.(time.Time)) {
			stated.Delete(k)
		}
		return true
	})
}

func statedAccepted(token string) bool {
	v, ok := stated.Load(statedKey(token))
	if !ok {
		return false
	}
	if time.Now().After(v.(time.Time)) {
		stated.Delete(statedKey(token))
		return false
	}
	return true
}

// statedClaims reads the claims of an unsigned token that was accepted. They are
// checked as a signed token's are, for all but the signature: expiry and audience.
func (a *AuthMeta) statedClaims(jwtStr string) (*CustomClaims, error) {
	if !statedAccepted(jwtStr) {
		return nil, errors.New("unable to parse jwt token:the token is unsigned, and was not stated by a caller who may state claims")
	}
	claims := &CustomClaims{authMeta: a}
	if _, _, err := jwt.NewParser().ParseUnverified(jwtStr, claims); err != nil {
		return nil, errors.Errorf("unable to parse jwt token:%v", err)
	}
	if err := jwt.NewValidator().Validate(claims); err != nil {
		return nil, errors.Errorf("unable to parse jwt token:%v", err)
	}
	if err := claims.validateAudience(); err != nil {
		return nil, err
	}
	return claims, nil
}

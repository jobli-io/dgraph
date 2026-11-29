/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package subscription

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"sync/atomic"
)

// SPIKE: an alpha tells its peers that subscriptions have to be looked at again by
// posting to their /admin/subscription/invalidate. That endpoint took the message from
// anyone who could reach the port: it is not an end user's call nor an operator's, so
// neither a tenant's token nor an ACL login fits it, and it was left with no check.
//
// The alphas of a cluster that runs with ACL share its secret. A message is signed with
// it (HMAC-SHA256 over the body) and a peer takes only a message so signed. Where the
// cluster has no ACL secret there is nothing to sign with, and the endpoint is as it was.
//
// A signed message can be replayed by someone who captured it. All that does is make the
// peers look at their subscriptions once more.

// PeerSignatureHeader carries the signature of a message between alphas.
const PeerSignatureHeader = "X-Dgraph-Peer-Signature"

var peerSecret atomic.Pointer[func() []byte]

// SetPeerSecret installs where the cluster's shared secret is read from. Call it during
// command setup.
func SetPeerSecret(f func() []byte) {
	if f == nil {
		peerSecret.Store(nil)
		return
	}
	peerSecret.Store(&f)
}

func sharedSecret() []byte {
	if f := peerSecret.Load(); f != nil {
		return (*f)()
	}
	return nil
}

// SignPeerMessage returns the signature of a message to a peer, or "" where the cluster
// has no secret to sign with.
func SignPeerMessage(payload []byte) string {
	key := sharedSecret()
	if len(key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyPeerMessage reports whether a message is a peer's: signed with the cluster's
// secret. Where the cluster has none, every message is taken, as before.
func VerifyPeerMessage(payload []byte, signature string) bool {
	want := SignPeerMessage(payload)
	if want == "" {
		return true
	}
	return hmac.Equal([]byte(want), []byte(signature))
}

/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package subscription

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAPeerMessageIsTakenOnlyWhenSignedWithTheClustersSecret(t *testing.T) {
	defer SetPeerSecret(nil)
	msg := []byte(`{"namespace":1,"types":["Candidate"]}`)

	// no secret: nothing to sign with, and every message is taken, as before
	SetPeerSecret(nil)
	require.Equal(t, "", SignPeerMessage(msg))
	require.True(t, VerifyPeerMessage(msg, ""))
	SetPeerSecret(func() []byte { return nil })
	require.True(t, VerifyPeerMessage(msg, ""))

	SetPeerSecret(func() []byte { return []byte("0123456789abcdef0123456789abcdef") })
	sig := SignPeerMessage(msg)
	require.Len(t, sig, 64)
	require.True(t, VerifyPeerMessage(msg, sig))
	require.False(t, VerifyPeerMessage(msg, ""), "an unsigned message")
	require.False(t, VerifyPeerMessage(msg, sig[:63]+"0"), "a wrong signature")
	require.False(t, VerifyPeerMessage([]byte(`{"namespace":2,"types":["Candidate"]}`), sig), "another message under this signature")

	// another cluster's secret
	SetPeerSecret(func() []byte { return []byte("another-secret-another-secret-00") })
	require.False(t, VerifyPeerMessage(msg, sig))
}

/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package authorization

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// The claim the engine settles for a request is what its rules read, and a request the
// engine settled nothing for reads its token as it is.
func TestTheSettledClaimIsRead(t *testing.T) {
	var meta *AuthMeta
	cc, err := meta.ExtractCustomClaims(WithSettledClaim(context.Background(), "ws", "acme"))
	require.NoError(t, err)
	require.Equal(t, "acme", cc.AuthVariables["ws"])

	cc, err = meta.ExtractCustomClaims(WithSettledClaim(context.Background(), "", "acme"))
	require.NoError(t, err)
	require.Empty(t, cc.AuthVariables)
}

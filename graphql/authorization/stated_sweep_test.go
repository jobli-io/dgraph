/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package authorization

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A stated token that is never read again is removed once it has lapsed.
func TestLapsedStatedTokensAreSwept(t *testing.T) {
	count := func() (n int) {
		stated.Range(func(_, _ any) bool { n++; return true })
		return n
	}
	before := count()
	now := time.Now()
	stated.Store(statedKey("lapsed.one."), now.Add(-time.Second))
	stated.Store(statedKey("lapsed.two."), now.Add(-time.Minute))
	stated.Store(statedKey("current.one."), now.Add(time.Hour))
	statedSwept.Store(0)
	sweepStated(now)
	require.Equal(t, before+1, count())
	require.True(t, statedAccepted("current.one."))

	// not again within the interval
	stated.Store(statedKey("lapsed.three."), now.Add(-time.Second))
	sweepStated(now.Add(time.Second))
	require.Equal(t, before+2, count())
	sweepStated(now.Add(2 * statedSweepEvery))
	require.Equal(t, before+1, count())
	stated.Delete(statedKey("current.one."))
}

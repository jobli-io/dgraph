/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package worker

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/posting"
	"github.com/dgraph-io/dgraph/v25/protos/pb"
	"github.com/dgraph-io/dgraph/v25/x"
)

// multiSortData: nodes 1..200 have rank = n % 20 (so 20 index buckets of 10 nodes each) and a
// unique seq; nodes 201..215 have a seq but no rank. Order: rank desc, seq asc.
func multiSortData(t *testing.T) (*svTestEnv, uint64, []uint64) {
	env := newSVTestEnv(t, `
		msRank: int @index(int) .
		msSeq: int .
	`)
	var rows []string
	for n := 1; n <= 215; n++ {
		if n <= 200 {
			rows = append(rows, fmt.Sprintf(`{"uid": "%#x", "msRank": %d, "msSeq": %d}`, n, n%20, 1000-n))
		} else {
			rows = append(rows, fmt.Sprintf(`{"uid": "%#x", "msSeq": %d}`, n, 1000-n))
		}
	}
	readTs := env.mutateJSONSet("[" + strings.Join(rows, ",") + "]")
	all := make([]uint64, 0, 215)
	for n := uint64(1); n <= 215; n++ {
		all = append(all, n)
	}
	return env, readTs, all
}

// expectedMultiSort is rank desc, seq asc, for the nodes with a rank; those without come last.
func expectedMultiSort() (valued []uint64, nulls map[uint64]bool) {
	for n := uint64(1); n <= 200; n++ {
		valued = append(valued, n)
	}
	sort.Slice(valued, func(i, j int) bool {
		ri, rj := valued[i]%20, valued[j]%20
		if ri != rj {
			return ri > rj
		}
		return 1000-valued[i] < 1000-valued[j]
	})
	nulls = map[uint64]bool{}
	for n := uint64(201); n <= 215; n++ {
		nulls[n] = true
	}
	return valued, nulls
}

func multiSortMessage(readTs uint64, uids []uint64, count, offset int32) *pb.SortMessage {
	return &pb.SortMessage{
		Order: []*pb.Order{
			{Attr: x.AttrInRootNamespace("msRank"), Desc: true},
			{Attr: x.AttrInRootNamespace("msSeq")},
		},
		UidMatrix: []*pb.List{{Uids: uids}},
		Count:     count,
		Offset:    offset,
		ReadTs:    readTs,
	}
}

// The index walk of a multi-key sort keeps whole buckets, so it can hold more than Count rows.
// The count still missing went negative and wrapped through uint64, and every UID the walk had
// not reached was appended for multiSort to fetch and sort: a page of 5 cost the whole input.
func TestMultiKeySortIndexWalkStaysNearThePage(t *testing.T) {
	_, readTs, all := multiSortData(t)
	r := sortWithIndex(context.Background(), multiSortMessage(readTs, all, 5, 0))
	require.NoError(t, r.err)
	// The first bucket (rank 19) holds 10 nodes, enough for a page of 5: nothing else is needed.
	require.Len(t, r.reply.UidMatrix[0].Uids, 10)
}

// Pages across the whole order, the last ones running into the nodes with no rank, must hold
// the rows the full sort gives, and as many as there are.
func TestMultiKeySortPages(t *testing.T) {
	_, readTs, all := multiSortData(t)
	valued, nulls := expectedMultiSort()
	ctx := context.Background()
	for _, count := range []int32{1, 5, 25, 30} {
		for _, offset := range []int32{0, 3, 10, 15, 185, 190, 195, 199, 200, 203, 214, 215} {
			res, err := processSort(ctx, multiSortMessage(readTs, all, count, offset))
			require.NoError(t, err)
			got := res.UidMatrix[0].Uids

			want := max(0, 215-int(offset)) // the worker package has its own min(a, b, c)
			if want > int(count) {
				want = int(count)
			}
			require.Len(t, got, want, "count %d offset %d", count, offset)

			// Rows with a rank are in the full sort's order; the rest are nodes with no rank.
			seen := map[uint64]bool{}
			for i, uid := range got {
				require.False(t, seen[uid], "count %d offset %d: %d twice", count, offset, uid)
				seen[uid] = true
				if pos := int(offset) + i; pos < len(valued) {
					require.Equal(t, valued[pos], uid, "count %d offset %d row %d", count, offset, i)
				} else {
					require.True(t, nulls[uid], "count %d offset %d row %d: %d has a rank", count, offset, i, uid)
				}
			}
		}
	}
}

// An eq() in a filter reads the index when the UIDs to filter are many next to the estimated
// size of the index lists, and the value of each UID when they are few.
func TestPlanForEqFilter(t *testing.T) {
	saved := Config
	t.Cleanup(func() { Config = saved })
	Config.TypeFilterUidLimit = 10

	pred := x.AttrInRootNamespace("planEqDeleted")
	token := "\x00false"
	posting.GetStatsHolder().ProcessEqPredicate(pred, []byte(token)) // makes the container
	posting.GetStatsHolder().InsertRecord(pred, []byte(token), 290000)

	uids := func(n int) []uint64 {
		out := make([]uint64, n)
		for i := range out {
			out[i] = uint64(i + 1)
		}
		return out
	}
	usesIndex := func(ratio uint64, n int) bool {
		Config.EqFilterIndexRatio = ratio
		fc := &functionContext{fname: eq, tokens: []string{token}}
		planForEqFilter(fc, pred, uids(n))
		if len(fc.tokens) > 0 {
			require.Equal(t, 1, fc.n)
			return true
		}
		require.Equal(t, n, fc.n)
		return false
	}

	// 0 keeps the ratio used before the setting: type-filter-uid-limit (10).
	require.False(t, usesIndex(0, 16000), "16,000 UIDs < 290,000/10: values")
	require.True(t, usesIndex(0, 40000), "40,000 UIDs >= 290,000/10: index")
	// A ratio of 1000: from 290 UIDs on, the index.
	require.True(t, usesIndex(1000, 16000))
	require.True(t, usesIndex(1000, 290))
	require.False(t, usesIndex(1000, 289))
	// Below type-filter-uid-limit UIDs, values, whatever the ratio.
	require.False(t, usesIndex(1000000, 9))
}

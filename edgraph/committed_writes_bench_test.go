/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"fmt"
	"testing"

	"github.com/dgraph-io/dgraph/v25/protos/pb"
	"github.com/dgraph-io/dgraph/v25/x"
)

// What noting a mutation costs, by its size: names and records, twelve predicates on
// each record, as a batch of candidates would write.
func BenchmarkNoteMutation(b *testing.B) {
	x.SetCommittedTxnNoter(func(*x.CommittedTxn) {})
	defer x.SetCommittedTxnNoter(nil)
	for _, n := range []int{12, 1200, 120000} {
		edges := make([]*pb.DirectedEdge, n)
		for i := range edges {
			edges[i] = &pb.DirectedEdge{Entity: uint64(0x100 + i/12), Attr: fmt.Sprintf("Candidate.field%d", i%12),
				Value: []byte("v"), Op: pb.DirectedEdge_SET}
		}
		b.Run(fmt.Sprintf("%d triples", n), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				noteMutation(7, 0, summarize(7, edges, nil), true, true)
			}
		})
	}
}

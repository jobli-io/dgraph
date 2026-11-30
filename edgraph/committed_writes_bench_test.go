/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package edgraph

import (
	"fmt"
	"testing"

	"github.com/dgraph-io/dgo/v250/protos/api"

	"github.com/dgraph-io/dgraph/v25/dql"
	"github.com/dgraph-io/dgraph/v25/x"
)

// What noting a mutation costs, by its size: it is one map insert for each triple, and
// what is told is the distinct predicates, however many triples there were.
func BenchmarkNoteMutation(b *testing.B) {
	x.SetRuleWriteNoter(func(uint64, []string, []string, bool, bool) {})
	defer x.SetRuleWriteNoter(nil)
	for _, n := range []int{10, 1000, 100000} {
		set := make([]*api.NQuad, n)
		for i := range set {
			set[i] = &api.NQuad{Subject: fmt.Sprintf("_:r%d", i/12), Predicate: fmt.Sprintf("Candidate.field%d", i%12),
				ObjectValue: &api.Value{Val: &api.Value_StrVal{StrVal: "v"}}}
		}
		gmu := []*dql.Mutation{{Set: set}}
		b.Run(fmt.Sprintf("%d triples", n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				noteMutation(7, 0, gmu, true, true)
			}
		})
	}
}

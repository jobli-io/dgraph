/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"encoding/json"
	"fmt"
	"testing"

	dgoapi "github.com/dgraph-io/dgo/v250/protos/api"
)

// What the GraphQL layer's account of a mutation costs (the path the commit layer
// replaces): reading the JSON mutation it sent, twelve predicates on each record, as a
// batch of candidates would write, and closing it into a Change. It is paid on top of
// what the store does with the same mutation.
func BenchmarkGraphQLLayerAccount(b *testing.B) {
	for _, records := range []int{1, 100, 10000} {
		docs := make([]map[string]interface{}, records)
		assigned := map[string]string{}
		for i := range docs {
			d := map[string]interface{}{"uid": fmt.Sprintf("_:Candidate_%d", i), "dgraph.type": []string{"Candidate"}}
			for f := 0; f < 11; f++ {
				d[fmt.Sprintf("Candidate.field%d", f)] = "v"
			}
			docs[i] = d
			assigned[fmt.Sprintf("Candidate_%d", i)] = fmt.Sprintf("0x%x", 0x100+i)
		}
		raw, _ := json.Marshal(docs)
		muts := []*dgoapi.Mutation{{SetJson: raw}}
		b.Run(fmt.Sprintf("%d triples", records*12), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				r := newReader()
				r.read(muts, assigned)
				_ = r.close(true, nil, nil)
			}
		})
	}
}

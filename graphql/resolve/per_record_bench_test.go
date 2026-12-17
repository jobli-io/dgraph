/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"fmt"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

const perRecordBenchSchema = `
	type Ad {
		id: ID!
		title: String @search(by: [exact])
		status: String @search(by: [hash]) @oldValue
			@default(add: {value: "DRAFT"}, update: {expr: "before.status"})
		sId: String @oldValue
		link: String @default(update: {expr: "(after.sId ?? \"\") != \"\" ? \"/files/\" + after.sId : nil"})
	}`

// The cost of rewriting an update of 1,000 records whose rules read each record's
// stored values: all of them the same (one write) and every other one different.
func BenchmarkUpdateRewriteOf1000(b *testing.B) {
	sch := test.LoadSchemaFromString(&testing.T{}, perRecordBenchSchema)
	op, err := sch.Operation(&schema.Request{Query: `mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`})
	if err != nil {
		b.Fatal(err)
	}
	mut := test.GetMutation(&testing.T{}, op)
	for _, same := range []bool{true, false} {
		uids := make([]string, 1000)
		rows := make([]map[string]interface{}, 1000)
		for i := range rows {
			uids[i] = fmt.Sprintf("0x%x", i+1)
			status := "DRAFT"
			if !same && i%2 == 1 {
				status = "ACTIVE"
			}
			rows[i] = map[string]interface{}{"uid": uids[i], "status": status, "sId": "f"}
		}
		b.Run(fmt.Sprintf("same=%v", same), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				rw := NewUpdateRewriter()
				if _, _, err := rw.RewriteQueries(context.Background(), mut); err != nil {
					b.Fatal(err)
				}
				rw.SetOldValue(UpdateMutationFilterVar, rows[len(rows)-1])
				rw.(interface{ SetMatched([]string) }).SetMatched(uids)
				rw.(interface {
					SetOldRows([]map[string]interface{})
				}).SetOldRows(rows)
				if _, err := rw.Rewrite(context.Background(), mut, map[string]string{}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

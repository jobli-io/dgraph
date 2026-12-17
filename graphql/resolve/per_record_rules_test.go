/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/stretchr/testify/require"
)

// A type whose rules keep a stored value (status), make one from another (link), write
// a record of the change made from the stored value (history), and refuse a change of
// a record in one state (locked).
const perRecordSchema = `
	type Ad {
		id: ID!
		title: String @search(by: [exact])
		status: String @search(by: [hash]) @oldValue
			@default(add: {value: "DRAFT"}, update: {expr: "before.status"})
		sId: String @oldValue
		link: String @default(update: {expr: "(after.sId ?? \"\") != \"\" ? \"/files/\" + after.sId : nil"})
		locked: Boolean @oldValue
		note: String @validate(update: {expr: "before.locked != true || input.note == nil", reason: "a locked ad keeps its note"})
		history: [Change] @hasInverse(field: of)
			@default(update: {expr: "[{ \"what\": \"was \" + (before.status ?? \"none\") }]"})
		tags: [Tag] @hasInverse(field: on)
	}
	type Change { id: ID! what: String of: Ad }
	type Tag { id: ID! name: String on: [Ad] }`

// rewritePerRecord rewrites an update of Ad as the resolver does: the records it names
// are read first (rows, in the order of uids), and handed to the rewriter.
func rewritePerRecord(t *testing.T, gql string, uids []string, rows []map[string]interface{}) (*UpsertMutation, error) {
	t.Helper()
	sch := test.LoadSchemaFromString(t, perRecordSchema)
	mut := softDeleteMutation(t, sch, gql)
	rw := NewUpdateRewriter()
	pre, _, err := rw.RewriteQueries(context.Background(), mut)
	require.NoError(t, err)
	require.Contains(t, dgraph.AsString(pre), "xx(func: type(Ad))", "the records named are not read before the update")
	merged := map[string]interface{}{}
	for _, r := range rows {
		for k, v := range r {
			merged[k] = v
		}
	}
	rw.SetOldValue(UpdateMutationFilterVar, merged)
	rw.(interface{ SetMatched([]string) }).SetMatched(uids)
	rw.(interface {
		SetOldRows([]map[string]interface{})
	}).SetOldRows(rows)
	upserts, err := rw.Rewrite(context.Background(), mut, map[string]string{})
	if err != nil {
		return nil, err
	}
	require.Len(t, upserts, 1)
	return upserts[0], nil
}

// setsByUID returns, for each mutation of the upsert, its set as a map, keyed by the
// block it writes ("uid(x)", "uid(x_p0)", ...). Two sets of one block are an error.
func setsByUID(t *testing.T, u *UpsertMutation) map[string]map[string]interface{} {
	t.Helper()
	out := map[string]map[string]interface{}{}
	for _, m := range u.Mutations {
		if len(m.SetJson) == 0 {
			continue
		}
		var set map[string]interface{}
		require.NoError(t, json.Unmarshal(m.SetJson, &set), string(m.SetJson))
		uid, _ := set["uid"].(string)
		require.NotContains(t, out, uid, "two sets for %s", uid)
		out[uid] = set
	}
	return out
}

func condOf(u *UpsertMutation, uid string) string {
	for _, m := range u.Mutations {
		if strings.Contains(string(m.SetJson), `"uid":"`+uid+`"`) {
			return m.Cond
		}
	}
	return ""
}

func rowsOf(status ...string) []map[string]interface{} {
	rows := make([]map[string]interface{}, len(status))
	for i, s := range status {
		rows[i] = map[string]interface{}{"uid": fmt.Sprintf("0x%x", i+1), "status": s}
	}
	return rows
}

func uidsOf(n int) []string {
	uids := make([]string, n)
	for i := range uids {
		uids[i] = fmt.Sprintf("0x%x", i+1)
	}
	return uids
}

// Mason's case on dev (9 and 17 Dec 2026): a draft and a live ad changed in one call. The
// status each keeps is its own: the live ad stays live, the draft a draft.
func TestPerRecord_EachRecordKeepsItsOwnStoredValue(t *testing.T) {
	cases := []struct {
		name   string
		status []string
	}{
		{"a draft and a live ad", []string{"DRAFT", "ACTIVE"}},
		{"a live ad and a draft (the other order)", []string{"ACTIVE", "DRAFT"}},
		{"a closed ad among live ones", []string{"ACTIVE", "CLOSED", "ACTIVE"}},
		{"one record without a status", []string{"ACTIVE", ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := rowsOf(tc.status...)
			for i, s := range tc.status {
				if s == "" {
					delete(rows[i], "status")
				}
			}
			u, err := rewritePerRecord(t,
				`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
				uidsOf(len(rows)), rows)
			require.NoError(t, err)
			sets := setsByUID(t, u)
			shared := sets["uid(x)"]
			require.Equal(t, "b", shared["Ad.title"], "what the caller sent is written once for all")
			require.NotContains(t, shared, "Ad.status", "no one record's status is written onto the rest")
			q := dgraph.AsString(u.Query)
			for i, s := range tc.status {
				block := fmt.Sprintf("x_p%d", i)
				require.Contains(t, q, fmt.Sprintf("%s as var(func: uid(x)) @filter(uid(0x%x))", block, i+1))
				own := sets["uid("+block+")"]
				require.NotNil(t, own, "record %d is written for", i)
				if s == "" {
					require.NotContains(t, own, "Ad.status", "a record without a status gets none")
				} else {
					require.Equal(t, s, own["Ad.status"])
				}
				require.Equal(t, fmt.Sprintf("@if(gt(len(x), 0) AND eq(len(%s), 1))", block), condOf(u, "uid("+block+")"),
					"a record the update leaves out when it runs gets nothing")
			}
		})
	}
}

// What every record comes to the same value for is written once, as before: no block
// for each record.
func TestPerRecord_SameValuesStayOneWrite(t *testing.T) {
	cases := []struct {
		name string
		gql  string
	}{
		{"the same stored status", `mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`},
		{"the caller sends the status", `mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {status: "CLOSED"}}) { numUids } }`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := []string{"DRAFT", "DRAFT", "DRAFT"}
			if strings.Contains(tc.gql, "CLOSED") {
				status = []string{"DRAFT", "ACTIVE", "SCHEDULED"}
			}
			rows := rowsOf(status...)
			for _, r := range rows {
				r["status"] = status[0]
			}
			if strings.Contains(tc.gql, "CLOSED") {
				// the history the default writes is made from each record's status: give
				// them one, so that only the status the caller sent is tested here
				rows = rowsOf("DRAFT", "DRAFT", "DRAFT")
			}
			u, err := rewritePerRecord(t, tc.gql, uidsOf(3), rows)
			require.NoError(t, err)
			require.NotContains(t, dgraph.AsString(u.Query), "x_p", "nothing is written for each record")
			sets := setsByUID(t, u)
			if strings.Contains(tc.gql, "CLOSED") {
				require.Equal(t, "CLOSED", sets["uid(x)"]["Ad.status"])
			} else {
				require.Equal(t, "DRAFT", sets["uid(x)"]["Ad.status"])
			}
		})
	}
}

// Mason's case of 17 Dec 2026: a note restored with its two files gave both one link. A
// value made from another of the record's own values is made for each.
func TestPerRecord_ValueMadeFromTheRecordsOwnValues(t *testing.T) {
	rows := []map[string]interface{}{
		{"uid": "0x1", "status": "DRAFT", "sId": "file-one"},
		{"uid": "0x2", "status": "DRAFT", "sId": "file-two"},
	}
	u, err := rewritePerRecord(t,
		`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
		uidsOf(2), rows)
	require.NoError(t, err)
	sets := setsByUID(t, u)
	require.NotContains(t, sets["uid(x)"], "Ad.link")
	require.Equal(t, "/files/file-one", sets["uid(x_p0)"]["Ad.link"])
	require.Equal(t, "/files/file-two", sets["uid(x_p1)"]["Ad.link"])
}

// A rule that refuses a record in one state refuses the update when any record it names
// is in that state, not only when the record read last is.
func TestPerRecord_RulesRefuseAnyRecord(t *testing.T) {
	for _, lockedAt := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("locked record %d", lockedAt), func(t *testing.T) {
			rows := rowsOf("DRAFT", "DRAFT", "DRAFT")
			rows[lockedAt]["locked"] = true
			_, err := rewritePerRecord(t,
				`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {note: "x"}}) { numUids } }`,
				uidsOf(3), rows)
			require.Error(t, err)
			require.Contains(t, err.Error(), "a locked ad keeps its note")
			require.Equal(t, 1, strings.Count(err.Error(), "a locked ad keeps its note"), "a refusal is told once")
		})
	}
	t.Run("no record locked", func(t *testing.T) {
		_, err := rewritePerRecord(t,
			`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {note: "x"}}) { numUids } }`,
			uidsOf(3), rowsOf("DRAFT", "DRAFT", "DRAFT"))
		require.NoError(t, err)
	})
}

// A new record made from each record's stored values is one record for each, tied back
// to its own record, and known by its own name.
func TestPerRecord_NewRecordMadeFromEachRecord(t *testing.T) {
	u, err := rewritePerRecord(t,
		`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
		uidsOf(2), rowsOf("DRAFT", "ACTIVE"))
	require.NoError(t, err)
	sets := setsByUID(t, u)
	require.NotContains(t, sets["uid(x)"], "Ad.history")
	names := map[string]bool{}
	for i, want := range []string{"was DRAFT", "was ACTIVE"} {
		block := fmt.Sprintf("x_p%d", i)
		hist, ok := sets["uid("+block+")"]["Ad.history"].([]interface{})
		require.True(t, ok, "record %d has its change", i)
		require.Len(t, hist, 1)
		change := hist[0].(map[string]interface{})
		require.Equal(t, want, change["Change.what"])
		require.Equal(t, map[string]interface{}{"uid": "uid(" + block + ")"}, change["Change.of"])
		name := change["uid"].(string)
		require.True(t, strings.HasPrefix(name, "_:") && strings.HasSuffix(name, fmt.Sprintf("_p%d", i)), name)
		names[name] = true
	}
	require.Len(t, names, 2, "two records, two new records")
}

// A new record the caller sends, the same for every record, is still one record.
func TestPerRecord_SharedNewRecordStaysOne(t *testing.T) {
	u, err := rewritePerRecord(t,
		`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {tags: [{name: "hot"}]}}) { numUids } }`,
		uidsOf(2), rowsOf("DRAFT", "ACTIVE"))
	require.NoError(t, err)
	sets := setsByUID(t, u)
	tags, ok := sets["uid(x)"]["Ad.tags"].([]interface{})
	require.True(t, ok, "the tag is in the one set")
	require.Len(t, tags, 1)
	for i := 0; i < 2; i++ {
		require.NotContains(t, sets[fmt.Sprintf("uid(x_p%d)", i)], "Ad.tags")
	}
}

// One record is rewritten as it always was.
func TestPerRecord_OneRecordAsBefore(t *testing.T) {
	u, err := rewritePerRecord(t,
		`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
		uidsOf(1), rowsOf("ACTIVE"))
	require.NoError(t, err)
	require.NotContains(t, dgraph.AsString(u.Query), "x_p")
	sets := setsByUID(t, u)
	require.Equal(t, "ACTIVE", sets["uid(x)"]["Ad.status"])
}

// More records than the most one mutation writes apiece, that the rules give different
// values: refused, and asked to be sent in pages, never written wrong.
func TestPerRecord_TooManyDifferentRecordsAreRefused(t *testing.T) {
	n := perRecordMax + 1
	status := make([]string, n)
	for i := range status {
		status[i] = "DRAFT"
	}
	status[n-1] = "ACTIVE"
	_, err := rewritePerRecord(t,
		`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
		uidsOf(n), rowsOf(status...))
	require.Error(t, err)
	require.Contains(t, err.Error(), fmt.Sprintf("update at most %d at a time", perRecordMax))
}

// As many records as that, all the same: one write, as before.
func TestPerRecord_ManySameRecordsAreOneWrite(t *testing.T) {
	n := perRecordMax + 1
	status := make([]string, n)
	for i := range status {
		status[i] = "DRAFT"
	}
	u, err := rewritePerRecord(t,
		`mutation { updateAd(input: {filter: {title: {eq: "a"}}, set: {title: "b"}}) { numUids } }`,
		uidsOf(n), rowsOf(status...))
	require.NoError(t, err)
	require.NotContains(t, dgraph.AsString(u.Query), "x_p")
}

// The copies each record's rewrite starts from share nothing that one rewrite changes.
func TestPerRecord_StartCopiesAreIndependent(t *testing.T) {
	set := map[string]interface{}{"title": "b", "tags": []interface{}{map[string]interface{}{"name": "hot"}}}
	xm := NewXidMetadata()
	xm.variableObjMap["Tag_1"] = map[string]interface{}{"name": "hot"}
	xm.pendingForwardRefs["Tag_1"] = &pendingForwardRef{refObjs: []map[string]interface{}{{"a": 1}}}
	vg := NewVariableGenerator()
	vg.counter = 3
	start := newRewriteStart(vg, xm, map[string]string{"Tag_1": "0x9"}, set, nil)

	one := start.copy()
	one.set["title"] = "changed"
	one.set["tags"].([]interface{})[0].(map[string]interface{})["name"] = "changed"
	one.xm.variableObjMap["Tag_1"]["name"] = "changed"
	one.xm.pendingForwardRefs["Tag_1"].refObjs = append(one.xm.pendingForwardRefs["Tag_1"].refObjs, nil)
	one.idExistence["Tag_1"] = "0x10"
	one.varGen.counter++
	one.varGen.xidVarNameMap["k"] = "v"

	two := start.copy()
	require.Equal(t, "b", two.set["title"])
	require.Equal(t, "hot", two.set["tags"].([]interface{})[0].(map[string]interface{})["name"])
	require.Equal(t, "hot", two.xm.variableObjMap["Tag_1"]["name"])
	require.Len(t, two.xm.pendingForwardRefs["Tag_1"].refObjs, 1)
	require.Equal(t, "0x9", two.idExistence["Tag_1"])
	require.Equal(t, 3, two.varGen.counter)
	require.NotContains(t, two.varGen.xidVarNameMap, "k")
	// and what they were copied from is as it was
	require.Equal(t, "b", set["title"])
	require.Equal(t, "hot", xm.variableObjMap["Tag_1"]["name"])
}

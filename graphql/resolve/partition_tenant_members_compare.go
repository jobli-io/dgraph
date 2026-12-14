/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"os"
	"sync/atomic"

	"github.com/golang/glog"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
)

// compareTenantQuestions, set by DGRAPH_GRANTS_COMPARE=1 in the alpha's environment, asks
// each tenant record's question also as it was before narrowMemberScans, and logs any
// answer that differs. It doubles the cost of the question: for test stacks only.
var compareTenantQuestions = os.Getenv("DGRAPH_GRANTS_COMPARE") == "1"

// TenantQuestionComparisons counts the comparisons made and those that differed.
var tenantCompared, tenantDiffered atomic.Uint64

func TenantQuestionComparisons() (compared, differed uint64) {
	return tenantCompared.Load(), tenantDiffered.Load()
}

func (g *callerGrants) compareTenantQuestion(typ schema.Type, narrowed answer) {
	if narrowed.unknown {
		return
	}
	text, ok := g.tenantRecordQuestionAs(typ, false)
	if !ok {
		return
	}
	scanned, err := runAuthorityQuery(g.ns, text)
	if err != nil {
		glog.Warningf("partition grants: comparison of the tenant question could not run: %v", err)
		return
	}
	tenantCompared.Add(1)
	if scanned.all != narrowed.all || scanned.none != narrowed.none || len(scanned.uids) != len(narrowed.uids) {
		tenantDiffered.Add(1)
		glog.Warningf("partition grants: TENANT QUESTION DIFFERS in namespace %d for %s: scanned all=%v none=%v held=%d, "+
			"narrowed all=%v none=%v held=%d", g.ns, g.caller, scanned.all, scanned.none, len(scanned.uids),
			narrowed.all, narrowed.none, len(narrowed.uids))
		return
	}
	glog.Infof("partition grants: tenant question compared in namespace %d: same (all=%v none=%v)",
		g.ns, narrowed.all, narrowed.none)
}

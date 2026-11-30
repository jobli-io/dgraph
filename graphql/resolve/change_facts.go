/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

// SPIKE: what a transaction changed, as the subscriptions are told it.
//
// A subscription is run again when a write touches what its query reads. The
// transaction layer says which records were written to and which predicates on each
// (edgraph/committed_writes.go, partition_writes.go invalidationOf), so the
// subscriptions can be asked a narrower question (see subscription/narrow.go).

// Change kinds.
const (
	ChangeAdd    = "add"
	ChangeUpdate = "update"
	ChangeDelete = "delete"
)

// Change is what one mutation wrote.
type Change struct {
	// Kind is ChangeAdd only when every root record is new: an add that found its
	// record already there (an upsert) is an update.
	Kind string `json:"kind,omitempty"`
	// Roots are the records of the mutated type that it made or matched.
	Roots []string `json:"roots,omitempty"`
	// New is every record it made, and NewTypes the dgraph.type values it gave them.
	New      []string `json:"new,omitempty"`
	NewTypes []string `json:"new_types,omitempty"`
	// Subjects is, for each record that was already there, the predicates written on it.
	Subjects map[string][]string `json:"subjects,omitempty"`
	// Objects is, for each record that was already there, the predicates of the edges
	// written that point at it.
	Objects map[string][]string `json:"objects,omitempty"`
	// Written is every predicate written, on any record.
	Written []string `json:"written,omitempty"`
	// Complete is false when it wrote to a record this could not name: then nothing
	// can be concluded from the lists above. Unnamed says what it could not name.
	Complete bool   `json:"complete,omitempty"`
	Unnamed  string `json:"unnamed,omitempty"`
	// StartTs is the transaction's that wrote it.
	StartTs uint64 `json:"start_ts,omitempty"`
}

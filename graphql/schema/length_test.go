/*
 * SPDX-FileCopyrightText: © Hypermode Inc. <hello@hypermode.com>
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

import (
	"strings"
	"testing"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/stretchr/testify/require"
)

const lengthSchema = `
extend schema @length(max: 1000)

interface Doc @length(max: 500) {
	id: ID!
	"What the document is about."
	body: String
	tags: [String] @length(max: 20)
}

type Memo implements Doc {
	id: ID!
	"The memo's subject line."
	subject: String @length(max: 100)
	sender: String
	pages: Int
}

type Letter implements Doc @length(max: 300) {
	id: ID!
	"""
	Who it is addressed to.
	"""
	recipient: String
}

type Plain {
	id: ID!
	note: String
}
`

func TestLengthSettledWhenLoaded(t *testing.T) {
	h, err := NewHandler(lengthSchema, false)
	require.NoError(t, err)
	sch, err := FromString(h.GQLSchema(), 0)
	require.NoError(t, err)

	max := func(typ, field string) int {
		return typeNamed(sch, typ).Field(field).MaxLength()
	}
	// the field's own
	require.Equal(t, 100, max("Memo", "subject"))
	require.Equal(t, 20, max("Memo", "tags"))
	// the type's, over the interface's
	require.Equal(t, 300, max("Letter", "recipient"))
	require.Equal(t, 300, max("Letter", "body"))
	// the interface that declares the field
	require.Equal(t, 500, max("Memo", "body"))
	require.Equal(t, 500, max("Doc", "body"))
	// the schema's
	require.Equal(t, 1000, max("Memo", "sender"))
	require.Equal(t, 1000, max("Plain", "note"))
	// not text
	require.Equal(t, 0, max("Memo", "pages"))
}

func TestLengthToldInDescriptions(t *testing.T) {
	h, err := NewHandler(lengthSchema, false)
	require.NoError(t, err)
	gen := h.GQLSchema()
	sch, err := FromString(gen, 0)
	require.NoError(t, err)

	desc := func(typ, field string) string {
		return typeNamed(sch, typ).Field(field).(*fieldDefinition).fieldDef.Description
	}
	require.Equal(t, "The memo's subject line.\n\nMaximum length: 100 characters.", desc("Memo", "subject"))
	require.Equal(t, "Maximum length: 1000 characters.", desc("Memo", "sender"))
	require.Equal(t, "Maximum length of each item: 20 characters.", desc("Memo", "tags"))
	// a field a type has from an interface keeps the interface's description
	require.Equal(t, "What the document is about.\n\nMaximum length: 500 characters.", desc("Memo", "body"))
	require.Equal(t, "Who it is addressed to.\n\nMaximum length: 300 characters.", desc("Letter", "recipient"))

	// the inputs an integrator writes with say it too
	for _, input := range []string{"input AddMemoInput", "input MemoPatch"} {
		start := strings.Index(gen, input)
		require.Greater(t, start, -1, input)
		block := gen[start : start+strings.Index(gen[start:], "}")]
		require.Contains(t, block, "Maximum length: 100 characters.", input)
		require.Contains(t, block, "Maximum length of each item: 20 characters.", input)
	}
}

func TestLengthDeclarationsRefused(t *testing.T) {
	for name, tc := range map[string]struct{ sch, want string }{
		"not text": {`type T { id: ID! n: Int @length(max: 5) }`,
			"@length can only be used on a String or [String] field, not Int"},
		"zero": {`type T { id: ID! s: String @length(max: 0) }`,
			"max must be a whole number of at least 1"},
		"not a number": {`type T { id: ID! s: String @length(max: "5") }`,
			"@length needs max: a whole number of characters"},
		"lambda": {`type T { id: ID! s: String @lambda @length(max: 5) }`,
			"@length cannot be used on a field that is not stored"},
		"schema twice": {"extend schema @length(max: 5)\nextend schema @length(max: 6)\ntype T { id: ID! s: String }",
			"@length is declared on the schema more than once"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewHandler(tc.sch, false)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestTooLong(t *testing.T) {
	require.Equal(t, "", TooLong("f", 0, strings.Repeat("x", 5000)))
	require.Equal(t, "", TooLong("f", 3, "abc"))
	require.Equal(t, "", TooLong("f", 3, "日本語")) // 3 characters, 9 bytes
	require.Equal(t, "Field f is 4 characters long, more than the 3 allowed", TooLong("f", 3, "日本語!"))
	require.Equal(t, "Field f: item 2 is 4 characters long, more than the 3 allowed",
		TooLong("f", 3, []interface{}{"ok", "four"}))
	require.Equal(t, "", TooLong("f", 3, 12345))
	require.Equal(t, "", TooLong("f", 3, nil))
}

func typeNamed(sch Schema, name string) Type {
	s := sch.(*schema)
	return &astType{typ: &ast.Type{NamedType: name}, inSchema: s, dgraphPredicate: s.dgraphPredicate}
}

func TestTruncateStrings(t *testing.T) {
	require.Equal(t, "abc", truncateStrings("abc", 3))
	require.Equal(t, "日本…", truncateStrings("日本語", 2))
	require.Equal(t, map[string]interface{}{"a": "xy…", "n": 7, "l": []interface{}{"ok", "lo…"}},
		truncateStrings(map[string]interface{}{"a": "xyz", "n": 7, "l": []interface{}{"ok", "long"}}, 2))
}

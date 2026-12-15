package resolve

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
)

// A similarToText search whose embedding cannot be made matches nothing; it was dropped and
// every record came back (15 Dec 2026).
func TestSimilarToTextFailsClosedWithoutItsEmbedding(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	sch := test.LoadSchemaFromString(t, `
type Thing {
	id: ID!
	name: String @search(by: [hash])
	search: [Float!] @embedding(provider: gemini, model: "gemini-embedding-001") @search(by: ["hnsw(metric: cosine)"])
}`)
	op, err := sch.Operation(&schema.Request{Query: `query { queryThing(filter: { search: { similarToText: { text: "nurse", topK: 3 } } }) { id } }`})
	require.NoError(t, err)
	dq, _, err := NewQueryRewriter().Rewrite(context.Background(), op.Queries()[0])
	require.NoError(t, err)
	q := dgraph.AsString(dq)
	if strings.Contains(q, "similar_to(") {
		t.Skip("an embedding was made here (a model is reachable): nothing to show")
	}
	require.Contains(t, q, "uid(0x0)", q)
}

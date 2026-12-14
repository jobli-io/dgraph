package resolve

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dgraph-io/dgraph/v25/graphql/dgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/test"
	"github.com/dgraph-io/dgraph/v25/x"
)

const seedSchema = `
type Placement {
	id: ID!
	forApplication: Application @search
}
type Application {
	id: ID!
	hasPlacement: [Placement] @hasInverse(field: forApplication)
	forJob: Job @search
}
type Job {
	id: ID!
	hasApplication: [Application] @hasInverse(field: forJob)
	forCompany: Company @search
}
type Company {
	id: ID!
	hasJob: [Job] @hasInverse(field: forCompany)
	name: String
}
`

// The DQL of queryPlacement with a filter through the placement's application and its job,
// in partition ns, with the type sizes given (as the engine would have counted them).
func seededDQL(t *testing.T, ns uint64, sizes map[string]int, filter string) string {
	t.Helper()
	sch := test.LoadSchemaFromString(t, seedSchema)

	x.SetPartitionNamespaces(true)
	defer x.SetPartitionNamespaces(false)
	wasOn := grantsConf.on
	EnablePartitionGrants(0, false, false, false)
	defer func() { grantsConf.on = wasOn }()

	typeSizes.mu.Lock()
	for typ, n := range sizes {
		typeSizes.known[fmt.Sprintf("%d\x00%s", ns, typ)] = typeSize{n: n, until: time.Now().Add(time.Hour)}
	}
	typeSizes.mu.Unlock()
	defer func() {
		typeSizes.mu.Lock()
		for typ := range sizes {
			delete(typeSizes.known, fmt.Sprintf("%d\x00%s", ns, typ))
		}
		typeSizes.mu.Unlock()
	}()

	op, err := sch.Operation(&schema.Request{Query: `query { queryPlacement(filter: ` + filter + `) { id } }`})
	require.NoError(t, err)
	ctx := x.AttachNamespace(context.Background(), ns)
	dq, _, err := NewQueryRewriter().Rewrite(ctx, op.Queries()[0])
	require.NoError(t, err)
	return dgraph.AsString(dq)
}

const guard = `{ forApplication: { forJob: { has: forCompany } } }`

// Few placements, many applications and many more jobs: the lookups start from the
// placements' applications and those applications' jobs, not from every job with a company.
func TestFilterSeededWhereTheParentsAreFew(t *testing.T) {
	q := seededDQL(t, 70001, map[string]int{"Placement": 1000, "Application": 5000, "Job": 40000}, guard)
	require.Contains(t, q, "Seed as Placement.forApplication", q)
	require.Contains(t, q, "Seed as Application.forJob", q)
	require.NotContains(t, q, "var(func: type(Job))", q)
	require.NotContains(t, q, "var(func: type(Application))", q)
}

// The jobs the applications point at are not fewer enough than the jobs: only the first
// lookup is seeded, the job's condition is looked up as it always was.
func TestFilterSeededOnlyAsFarAsItPays(t *testing.T) {
	q := seededDQL(t, 70002, map[string]int{"Placement": 1000, "Application": 5000, "Job": 3000}, guard)
	require.Contains(t, q, "Seed as Placement.forApplication", q)
	require.NotContains(t, q, "Seed as Application.forJob", q)
	require.Contains(t, q, "type(Job)", q)
}

// As many placements as applications: nothing is seeded, the filter is what it was.
func TestFilterNotSeededWhereTheParentsAreMany(t *testing.T) {
	q := seededDQL(t, 70003, map[string]int{"Placement": 5000, "Application": 5000, "Job": 40000}, guard)
	require.NotContains(t, q, "Seed", q)
}

// The sizes are not known (one of them could not be counted): nothing is seeded.
func TestFilterNotSeededWithoutSizes(t *testing.T) {
	q := seededDQL(t, 70004, map[string]int{"Placement": 1000}, guard)
	require.NotContains(t, q, "Seed", q)
}

// A lookup the request declares REVERSE stays REVERSE, however few the parents.
func TestFilterNotSeededWhereDeclaredReverse(t *testing.T) {
	q := seededDQL(t, 70005, map[string]int{"Placement": 1000, "Application": 5000, "Job": 40000},
		`{ forApplication: { _metadata: { lookup: REVERSE }, forJob: { has: forCompany } } }`)
	require.NotContains(t, q, "Seed as Placement.forApplication", q)
	require.True(t, strings.Contains(q, "Application.hasPlacement"), q)
}

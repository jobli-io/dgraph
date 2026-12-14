package resolve

import (
	"fmt"
	"sync"
	"time"

	"github.com/golang/glog"
	"golang.org/x/sync/singleflight"

	"github.com/dgraph-io/dgraph/v25/dql"
)

// How many records of a type a partition holds, for one choice of the query rewriter: where
// a filter through a related record starts (filterSeed). Asked on the engine's own authority,
// in the caller's partition, and kept for typeSizeTTL: only how fast a query runs depends on
// it, never which records it answers, so an old count does no harm.
const typeSizeTTL = 10 * time.Minute

// seedRatio: a filter through an edge is asked of the records the parents point at only when
// the parents are this many times fewer than the records of the type the edge leads to.
// Measured on dev's demo workspace (14 Dec 2026): placements (1,045) through their
// application (5,108) and its job (40,022) 326 -> 75 ms seeded; jobs (40,022) through their
// category (a few dozen) 169 -> 311 ms seeded; applications (5,108) through their candidate
// and status 56 -> 78 ms seeded. Seeding walks every parent's edge; the lookup it replaces
// reads the related type's records and their rules.
const seedRatio = 4

var typeSizes = struct {
	mu      sync.Mutex
	known   map[string]typeSize
	flights singleflight.Group
}{known: make(map[string]typeSize)}

type typeSize struct {
	n     int
	until time.Time
}

// typeSize returns how many records of the dgraph types named the request's partition holds
// (all of them, trashed ones too), and false when that is not known: no partition grants on
// this request, or the count could not be read.
func (g *callerGrants) typeSize(types ...string) (int, bool) {
	if g == nil || len(types) == 0 {
		return 0, false
	}
	total := 0
	for _, typ := range types {
		n, ok := g.oneTypeSize(typ)
		if !ok {
			return 0, false
		}
		total += n
	}
	return total, true
}

func (g *callerGrants) oneTypeSize(typ string) (int, bool) {
	key := fmt.Sprintf("%d\x00%s", g.ns, typ)
	now := time.Now()
	typeSizes.mu.Lock()
	s, ok := typeSizes.known[key]
	typeSizes.mu.Unlock()
	if ok && now.Before(s.until) {
		return s.n, true
	}
	v, err, _ := typeSizes.flights.Do(key, func() (interface{}, error) {
		out, err := readPartition(g.ns, fmt.Sprintf("{ n(func: type(%s)) { count: count(uid) } }", typ))
		if err != nil {
			return 0, err
		}
		return counted(out["n"]), nil
	})
	if err != nil {
		glog.Warningf("partition type sizes: could not count %s in namespace %d: %v", typ, g.ns, err)
		return 0, false
	}
	n := v.(int)
	typeSizes.mu.Lock()
	if len(typeSizes.known) >= maxCachedGrants {
		typeSizes.known = make(map[string]typeSize)
	}
	typeSizes.known[key] = typeSize{n: n, until: now.Add(typeSizeTTL)}
	typeSizes.mu.Unlock()
	return n, true
}

// seed is where the records a query's own filter is asked of come from, and about how many
// there are (see authRewriter.filterSeed).
type seed struct {
	fn  *dql.Function
	est int
}

// rootSeed is the seed of a query whose records are read by fn (type(T), or uid(...) of the
// IDs it names): nil when how many there are is not known, and the filter is then built as
// it always was.
func (authRw *authRewriter) rootSeed(fn *dql.Function) *seed {
	if fn == nil || authRw.grants == nil {
		return nil
	}
	cp := *fn
	switch {
	case fn.Name == "uid" && len(fn.UID) > 0 && len(fn.Args) == 0:
		return &seed{fn: &cp, est: len(fn.UID)}
	case fn.Name == "type" && len(fn.Args) == 1:
		if n, ok := authRw.grants.typeSize(fn.Args[0].Value); ok {
			return &seed{fn: &cp, est: n}
		}
	}
	return nil
}

// seedsTo says whether a filter through an edge, from parents seeded by s, to records of
// the types named, is better asked of the records the parents point at; and, if so, about
// how many of those there are (many is whether the edge holds a list).
func (authRw *authRewriter) seedsTo(s *seed, types []string, many bool) (int, bool) {
	if s == nil || len(types) == 0 {
		return 0, false
	}
	n, ok := authRw.grants.typeSize(types...)
	if !ok || s.est*seedRatio > n {
		return 0, false
	}
	if many {
		return n, true
	}
	return s.est, true
}

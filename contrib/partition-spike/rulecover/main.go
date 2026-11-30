// Command rulecover loads a GraphQL schema file the way an alpha does and prints, for
// every type that has a query or a mutation, which of its operations have no rule at
// all once the schema's rules are composed (own @auth, interfaces, cascades). An
// operation with no rule is open to every caller the request is admitted for. It
// starts nothing and writes nothing.
//
//	go run ./contrib/partition-spike/rulecover ../graph/.graphql
//
// Directives that call lambda are dropped before the load: there is no lambda here to
// call, and they do not bear on the rules.
package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
	"github.com/dgraph-io/ristretto/v2/z"
)

func dropLambdaDirectives(s string) string {
	var out strings.Builder
	skipStr := func(i int) int {
		if strings.HasPrefix(s[i:], `"""`) {
			j := strings.Index(s[i+3:], `"""`)
			return i + 3 + j + 3
		}
		j := i + 1
		for s[j] != '"' {
			if s[j] == '\\' {
				j++
			}
			j++
		}
		return j + 1
	}
	dropped := 0
	i := 0
	for i < len(s) {
		c := s[i]
		if c == '"' {
			j := skipStr(i)
			out.WriteString(s[i:j])
			i = j
			continue
		}
		if c == '#' {
			j := strings.IndexByte(s[i:], '\n')
			if j < 0 {
				j = len(s) - i
			}
			out.WriteString(s[i : i+j])
			i += j
			continue
		}
		if c == '@' {
			for _, name := range []string{"@validate", "@postValidate", "@default"} {
				if strings.HasPrefix(s[i:], name) {
					k := i + len(name)
					for k < len(s) && (s[k] == ' ' || s[k] == '\n' || s[k] == '\t') {
						k++
					}
					if k < len(s) && s[k] == '(' {
						d, e := 0, k
						for e < len(s) {
							if s[e] == '"' {
								e = skipStr(e)
								continue
							}
							if s[e] == '(' {
								d++
							} else if s[e] == ')' {
								d--
								if d == 0 {
									break
								}
							}
							e++
						}
						if strings.Contains(s[k:e], "callLambda") {
							dropped++
							i = e + 1
							goto next
						}
					}
				}
			}
		}
		out.WriteByte(c)
		i++
	next:
	}
	fmt.Fprintln(os.Stderr, "dropped lambda-calling directives (in memory):", dropped)
	return out.String()
}

func main() {
	// rulecover <schema file> predicates: the predicates the schema's rules read,
	// which are the ones a write to which makes an alpha forget what it remembered
	// about every caller of the partition.
	listPredicates := len(os.Args) == 3 && os.Args[2] == "predicates"
	if len(os.Args) != 2 && !listPredicates {
		fmt.Fprintln(os.Stderr, "usage: rulecover <schema file> [predicates]")
		os.Exit(2)
	}
	text, err := os.ReadFile(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	x.Config.GraphQL = z.NewSuperFlag("lambda-url=http://localhost:1/graphql-worker;").MergeAndCheckDefault("lambda-url=;")
	h, err := schema.NewHandler(dropLambdaDirectives(string(text)), false)
	if err != nil {
		fmt.Fprintln(os.Stderr, "the schema does not load:", err)
		os.Exit(1)
	}
	sch, err := schema.FromString(h.GQLSchema(), 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sch.SetMeta(h.MetaInfo())
	if listPredicates {
		read, all := sch.RulePredicates()
		names := make([]string, 0, len(read))
		for p := range read {
			names = append(names, p)
		}
		sort.Strings(names)
		for _, p := range names {
			fmt.Println(p)
		}
		fmt.Fprintf(os.Stderr, "%d predicates read by the rules; every write counts: %v\n", len(names), all)
		return
	}

	type ops struct {
		t                          schema.Type
		query, add, update, delete bool // the operation is generated
	}
	types := map[string]*ops{}
	of := func(t schema.Type) *ops {
		if t == nil || t.Name() == "" {
			return &ops{}
		}
		if types[t.Name()] == nil {
			types[t.Name()] = &ops{t: t}
		}
		return types[t.Name()]
	}
	for _, kind := range []schema.QueryType{schema.FilterQuery, schema.GetQuery, schema.AggregateQuery} {
		for _, q := range sch.Queries(kind) {
			sel := "{ __typename }"
			if kind == schema.AggregateQuery {
				sel = "{ count }"
			}
			arg := ""
			if kind == schema.GetQuery {
				continue // a get needs an argument of the type's own; the list query stands for it
			}
			op, err := sch.Operation(&schema.Request{Query: "query { " + q + arg + " " + sel + " }"})
			if err != nil || len(op.Queries()) == 0 {
				continue
			}
			t := op.Queries()[0].ConstructedFor()
			of(t).query = true
		}
	}
	for kind, set := range map[schema.MutationType]func(*ops){
		schema.AddMutation:    func(o *ops) { o.add = true },
		schema.UpdateMutation: func(o *ops) { o.update = true },
		schema.DeleteMutation: func(o *ops) { o.delete = true },
	} {
		for _, m := range sch.Mutations(kind) {
			var doc string
			switch kind {
			case schema.AddMutation:
				doc = "mutation { " + m + "(input: []) { numUids } }"
			case schema.UpdateMutation:
				doc = "mutation { " + m + "(input: { filter: {} }) { numUids } }"
			default:
				doc = "mutation { " + m + "(filter: {}) { numUids } }"
			}
			op, err := sch.Operation(&schema.Request{Query: doc})
			if err != nil || len(op.Mutations()) == 0 {
				continue
			}
			set(of(op.Mutations()[0].MutatedType()))
		}
	}

	names := make([]string, 0, len(types))
	for n := range types {
		names = append(names, n)
	}
	sort.Strings(names)
	open, total := 0, 0
	fmt.Printf("%-40s %-8s %s\n", "type", "plane", "operations generated with no rule")
	for _, n := range names {
		o := types[n]
		if o.t.IsInterface() {
			// an interface is answered by the rules of the types that implement it
			continue
		}
		var rules *schema.AuthContainer
		if a := o.t.AuthRules(); a != nil {
			rules = a.Rules
		}
		var missing []string
		check := func(generated bool, name string, rn func() *schema.RuleNode) {
			if !generated {
				return
			}
			total++
			if rules == nil || rn() == nil {
				missing = append(missing, name)
				open++
			}
		}
		check(o.query, "query", func() *schema.RuleNode { return rules.Query })
		check(o.add, "add", func() *schema.RuleNode { return rules.Add })
		check(o.update, "update", func() *schema.RuleNode { return rules.Update })
		check(o.delete, "delete", func() *schema.RuleNode { return rules.Delete })
		if len(missing) == 0 {
			continue
		}
		plane := "tenant"
		if o.t.Plane() == schema.PlaneControl {
			plane = "control"
		}
		fmt.Printf("%-40s %-8s %s\n", n, plane, strings.Join(missing, ", "))
	}
	fmt.Printf("%d of %d generated operations have no rule (interfaces left out)\n", open, total)
}

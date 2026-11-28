/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package schema

// SPIKE: the predicates the schema's rules read.
//
// What a rule says about a caller is remembered for a while (resolve/partition_grants.go).
// A write to anything a rule reads can change what it says, and a write to anything
// else cannot: this is the list that tells the two apart. It is read off the rules as
// the schema declares them: the fields a rule selects, the fields its filters test,
// and the edges a cascade walks.

// RulePredicates returns the predicates the rules of the schema read. all is true if
// some rule cannot be read for what it touches (a rule written in DQL, or one that
// could not be walked): then any write may matter.
func (s *schema) RulePredicates() (preds map[string]bool, all bool) {
	if s == nil {
		return nil, true
	}
	s.rulePredsOnce.Do(func() {
		s.rulePreds = make(map[string]bool)
		defer func() {
			if recover() != nil {
				s.rulePredsAll = true
			}
		}()
		for _, ta := range s.authRules {
			if ta == nil {
				continue
			}
			s.ruleContainerPredicates(ta.Rules)
			for _, f := range ta.Fields {
				s.ruleContainerPredicates(f)
			}
		}
	})
	return s.rulePreds, s.rulePredsAll
}

func (s *schema) ruleContainerPredicates(ac *AuthContainer) {
	if ac == nil {
		return
	}
	for _, rn := range []*RuleNode{ac.Password, ac.Query, ac.Add, ac.Update, ac.Delete} {
		s.ruleNodePredicates(rn)
	}
}

func (s *schema) ruleNodePredicates(rn *RuleNode) {
	if rn == nil {
		return
	}
	for _, c := range rn.Or {
		s.ruleNodePredicates(c)
	}
	for _, c := range rn.And {
		s.ruleNodePredicates(c)
	}
	s.ruleNodePredicates(rn.Not)
	s.ruleNodePredicates(rn.CascadeWrapInner)
	for _, pred := range []string{rn.CascadeEdgePred, rn.CascadeBundlePred, rn.CascadeWrapPred, rn.CascadeInversePred} {
		if pred != "" {
			s.rulePreds[pred] = true
		}
	}
	if rn.DQLRule != nil {
		s.rulePredsAll = true
	}
	if rn.Rule != nil {
		s.ruleFieldPredicates(rn.Rule)
	}
	// a rule asked of the tenant reads what its own query reads
	if rn.RBACRule != nil {
		s.ruleNodePredicates(s.tenantRules[rn.RBACRule.Variable])
	}
}

func (s *schema) ruleFieldPredicates(f Field) {
	if f == nil {
		return
	}
	if pred := f.DgraphPredicate(); pred != "" {
		s.rulePreds[pred] = true
	}
	if typ := f.Type(); typ != nil {
		s.ruleFilterPredicates(typ, f.ArgValue("filter"))
	}
	for _, c := range f.SelectionSet() {
		s.ruleFieldPredicates(c)
	}
}

func (s *schema) ruleFilterPredicates(typ Type, filter interface{}) {
	switch v := filter.(type) {
	case []interface{}:
		for _, item := range v {
			s.ruleFilterPredicates(typ, item)
		}
	case map[string]interface{}:
		for key, val := range v {
			switch key {
			case "and", "or", "not":
				s.ruleFilterPredicates(typ, val)
			case "has":
				names, _ := val.([]interface{})
				for _, n := range names {
					if name, ok := n.(string); ok {
						if fd := typ.Field(name); fd != nil {
							s.rulePreds[fd.DgraphPredicate()] = true
						}
					}
				}
			default:
				fd := typ.Field(key)
				if fd == nil {
					continue
				}
				s.rulePreds[fd.DgraphPredicate()] = true
				if t := fd.Type(); t != nil && !t.IsInbuiltOrEnumType() {
					s.ruleFilterPredicates(t, val)
				}
			}
		}
	}
}

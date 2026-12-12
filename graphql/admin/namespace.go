/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/dgraph-io/dgraph/v25/edgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/resolve"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/subscription"
	"github.com/dgraph-io/dgraph/v25/x"
)

type addNamespaceInput struct {
	Password string
	Name     string
}

type nameNamespaceInput struct {
	NamespaceId int
	Name        string
}

type deleteNamespaceInput struct {
	NamespaceId *int
	Name        string
}

func resolveAddNamespace(ctx context.Context, m schema.Mutation) (*resolve.Resolved, bool) {
	req, err := getAddNamespaceInput(m)
	if err != nil {
		return resolve.EmptyResult(m, err), false
	}
	if req.Password == "" {
		// Use the default password, if the user does not specify.
		req.Password = "password"
	}
	var ns uint64
	if ns, err = (&edgraph.Server{}).CreateNamedNamespace(ctx, req.Password, req.Name); err != nil {
		return resolve.EmptyResult(m, err), false
	}
	return resolve.DataResult(
		m,
		map[string]interface{}{m.Name(): map[string]interface{}{
			"namespaceId": json.Number(strconv.Itoa(int(ns))),
			"message":     "Created namespace successfully",
		}},
		nil,
	), true
}

func resolveDeleteNamespace(ctx context.Context, m schema.Mutation) (*resolve.Resolved, bool) {
	req, err := getDeleteNamespaceInput(m)
	if err != nil {
		return resolve.EmptyResult(m, err), false
	}
	// SPIKE: a namespace is deleted by its ID or by the name it is registered under.
	var ns uint64
	switch {
	case req.Name != "":
		id, found, err := edgraph.NamespaceByName(ctx, req.Name)
		if err != nil {
			return resolve.EmptyResult(m, err), false
		}
		if !found {
			return resolve.EmptyResult(m, fmt.Errorf("no namespace is registered under the name %q", req.Name)), false
		}
		if req.NamespaceId != nil && uint64(*req.NamespaceId) != id {
			return resolve.EmptyResult(m, fmt.Errorf("the name %q is registered to namespace %d, not %d",
				req.Name, id, *req.NamespaceId)), false
		}
		ns = id
	case req.NamespaceId != nil:
		ns = uint64(*req.NamespaceId)
	default:
		return resolve.EmptyResult(m, errors.New("give the namespace to delete: namespaceId or name")), false
	}
	// No one can delete the galaxy(default) namespace.
	if ns == x.RootNamespace {
		return resolve.EmptyResult(m, errors.New("Cannot delete default namespace")), false
	}
	// A caller who is not a superadmin got here as one of the deployment's services,
	// and drops only a namespace whose removal has been asked for.
	if edgraph.AuthorizeCapability(ctx, edgraph.CapClusterAdmin) != nil {
		entry, found, err := edgraph.NamespaceEntryOf(ctx, ns)
		if err != nil {
			return resolve.EmptyResult(m, err), false
		}
		if !found || entry.Removal == nil {
			return resolve.EmptyResult(m, fmt.Errorf(
				"the removal of namespace %d has not been asked for: only a superadmin may delete it", ns)), false
		}
	}
	if err = (&edgraph.Server{}).DeleteNamespace(ctx, ns); err != nil {
		return resolve.EmptyResult(m, err), false
	}
	// what this alpha's tenant resolver remembers of it goes with it, and the other
	// alphas' too
	x.ForgetTenant(ns)
	subscription.TellTenantForgotten(ns)
	dropOp := "DROP_NS;" + fmt.Sprintf("%#x", ns)
	if err = edgraph.InsertDropRecord(ctx, dropOp); err != nil {
		return resolve.EmptyResult(m, err), false
	}
	return resolve.DataResult(
		m,
		map[string]interface{}{m.Name(): map[string]interface{}{
			"namespaceId": json.Number(strconv.FormatUint(ns, 10)),
			"message":     "Deleted namespace successfully",
		}},
		nil,
	), true
}

// resolveNameNamespace gives a namespace its name in the registry of namespaces,
// writing its record if it has none.
func resolveNameNamespace(ctx context.Context, m schema.Mutation) (*resolve.Resolved, bool) {
	inputByts, err := json.Marshal(m.ArgValue(schema.InputArgName))
	if err != nil {
		return resolve.EmptyResult(m, schema.GQLWrapf(err, "couldn't get input argument")), false
	}
	var req nameNamespaceInput
	if err = json.Unmarshal(inputByts, &req); err != nil {
		return resolve.EmptyResult(m, schema.GQLWrapf(err, "couldn't get input argument")), false
	}
	if err = (&edgraph.Server{}).NameNamespace(ctx, uint64(req.NamespaceId), req.Name); err != nil {
		return resolve.EmptyResult(m, err), false
	}
	// what this alpha's tenant resolver remembers of the namespace was under its old
	// name: a renamed tenant is not found by that name any more
	x.ForgetTenant(uint64(req.NamespaceId))
	subscription.TellTenantForgotten(uint64(req.NamespaceId))
	return resolve.DataResult(
		m,
		map[string]interface{}{m.Name(): map[string]interface{}{
			"namespaceId": json.Number(strconv.Itoa(req.NamespaceId)),
			"message":     "Named namespace successfully",
		}},
		nil,
	), true
}

func getAddNamespaceInput(m schema.Mutation) (*addNamespaceInput, error) {
	inputArg := m.ArgValue(schema.InputArgName)
	inputByts, err := json.Marshal(inputArg)
	if err != nil {
		return nil, schema.GQLWrapf(err, "couldn't get input argument")
	}

	var input addNamespaceInput
	err = json.Unmarshal(inputByts, &input)
	return &input, schema.GQLWrapf(err, "couldn't get input argument")
}

func getDeleteNamespaceInput(m schema.Mutation) (*deleteNamespaceInput, error) {
	inputArg := m.ArgValue(schema.InputArgName)
	inputByts, err := json.Marshal(inputArg)
	if err != nil {
		return nil, schema.GQLWrapf(err, "couldn't get input argument")
	}

	var input deleteNamespaceInput
	err = json.Unmarshal(inputByts, &input)
	return &input, schema.GQLWrapf(err, "couldn't get input argument")
}

// resolveNamespaceRemovals lists the namespaces whose tenant record is in the Trash and
// those whose removal has been asked for, from the registry.
func resolveNamespaceRemovals(ctx context.Context, q schema.Query) *resolve.Resolved {
	entries, err := edgraph.RegisteredNamespaces(ctx)
	if err != nil {
		return resolve.EmptyResult(q, err)
	}
	results := make([]map[string]interface{}, 0)
	for _, e := range entries {
		if e.Closed == nil && e.Removal == nil {
			continue
		}
		row := map[string]interface{}{
			"namespaceId": json.Number(strconv.FormatUint(e.Id, 10)),
			"name":        e.Name,
			"closed":      nil,
			"removal":     nil,
		}
		if e.Closed != nil {
			row["closed"] = e.Closed.UTC().Format(time.RFC3339)
		}
		if e.Removal != nil {
			row["removal"] = e.Removal.UTC().Format(time.RFC3339)
		}
		results = append(results, row)
	}
	return resolve.DataResult(q, map[string]interface{}{q.Name(): results}, nil)
}

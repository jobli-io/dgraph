/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package resolve

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/golang/glog"
	"github.com/pkg/errors"

	"github.com/dgraph-io/dgraph/v25/graphql/authorization"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/x"
)

type webhookPayload struct {
	Resolver   string             `json:"resolver"`
	AccessJWT  string             `json:"X-Dgraph-AccessToken,omitempty"`
	AuthHeader *authHeaderPayload `json:"authHeader,omitempty"`
	Event      eventPayload       `json:"event"`
}

type authHeaderPayload struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type eventPayload struct {
	Typename  string              `json:"__typename"`
	Operation schema.MutationType `json:"operation"`
	CommitTs  uint64              `json:"commitTs"`
	Add       *addEvent           `json:"add,omitempty"`
	Update    *updateEvent        `json:"update,omitempty"`
	Delete    *deleteEvent        `json:"delete,omitempty"`
}

type addEvent struct {
	RootUIDs []string                 `json:"rootUIDs"`
	NewUIDs  map[string][]string      `json:"newUIDs"`
	Input    []interface{}            `json:"input"`
	After    []map[string]interface{} `json:"after,omitempty"`
}

type updateEvent struct {
	RootUIDs    []string                 `json:"rootUIDs"`
	SetPatch    interface{}              `json:"setPatch"`
	RemovePatch interface{}              `json:"removePatch"`
	Before      []map[string]interface{} `json:"before,omitempty"`
	After       []map[string]interface{} `json:"after,omitempty"`
	// SoftDeleted holds the records the update flagged with its own, by type: the
	// records its roots own (soft_delete.go). Absent unless the update soft-deleted.
	SoftDeleted map[string][]string `json:"softDeleted,omitempty"`
}

type deleteEvent struct {
	RootUIDs []string                 `json:"rootUIDs"`
	Before   []map[string]interface{} `json:"before,omitempty"`
}

// sendWebhookEvent forms an HTTP payload required for the webhooks configured with @lambdaOnMutate
// directive, and then sends that payload to the lambda URL configured with Alpha. There is no
// guarantee that the payload will be delivered successfully to the lambda server.
func sendWebhookEvent(ctx context.Context, m schema.Mutation, commitTs uint64,
	rootUIDs []string, newUIDs map[string][]string, beforePayload, afterPayload []map[string]interface{},
	softDeleted map[string][]string) {
	accessJWT, _ := x.ExtractJwt(ctx)
	var authHeader *authHeaderPayload
	if m.GetAuthMeta() != nil {
		authHeader = &authHeaderPayload{
			Key:   m.GetAuthMeta().GetHeader(),
			Value: authorization.GetJwtToken(ctx),
		}
	}

	payload := webhookPayload{
		Resolver:   "$webhook",
		AccessJWT:  accessJWT,
		AuthHeader: authHeader,
		Event: eventPayload{
			Typename:  m.MutatedType().Name(),
			Operation: m.MutationType(),
			CommitTs:  commitTs,
		},
	}

	switch payload.Event.Operation {
	case schema.AddMutation:
		input, _ := m.ArgValue(schema.InputArgName).([]interface{})
		addEv := &addEvent{
			RootUIDs: rootUIDs,
			NewUIDs:  newUIDs,
			Input:    input,
		}
		if len(afterPayload) > 0 {
			addEv.After = afterPayload
		}
		payload.Event.Add = addEv
	case schema.UpdateMutation:
		inp, _ := m.ArgValue(schema.InputArgName).(map[string]interface{})
		updEv := &updateEvent{
			RootUIDs:    rootUIDs,
			SetPatch:    inp["set"],
			RemovePatch: inp["remove"],
			SoftDeleted: softDeleted,
		}
		if len(beforePayload) > 0 {
			updEv.Before = beforePayload
		}
		if len(afterPayload) > 0 {
			updEv.After = afterPayload
		}
		payload.Event.Update = updEv
	case schema.DeleteMutation:
		delEv := &deleteEvent{RootUIDs: rootUIDs}
		if len(beforePayload) > 0 {
			delEv.Before = beforePayload
		}
		payload.Event.Delete = delEv
	}

	b, err := json.Marshal(payload)
	if err != nil {
		glog.Error(errors.Wrap(err, "error marshalling webhook payload"))
		// don't care to send the payload if there are JSON marshalling errors
		return
	}

	// send the request
	ns, _ := x.ExtractNamespace(ctx)
	headers := http.Header{}
	headers.Set("Content-Type", "application/json")
	resp, err := schema.MakeHttpRequest(nil, http.MethodPost, x.LambdaUrl(ns), headers, b)

	// just log the response errors, if any.
	if err != nil {
		glog.V(3).Info(errors.Wrap(err, "unable to send webhook event"))
		return
	}

	defer func() {
		if err = resp.Body.Close(); err != nil {
			glog.Errorf("Error while closing response body: %v", err)
		}
	}()

	if resp != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		glog.V(3).Info(errors.Errorf("got unsuccessful status from webhook: %s", resp.Status))
	}
}

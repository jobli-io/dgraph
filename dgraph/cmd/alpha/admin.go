/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package alpha

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/dgraph-io/dgraph/v25/graphql/admin"
	"github.com/dgraph-io/dgraph/v25/graphql/resolve"
	"github.com/dgraph-io/dgraph/v25/graphql/schema"
	"github.com/dgraph-io/dgraph/v25/graphql/subscription"
	"github.com/dgraph-io/dgraph/v25/worker"
	"github.com/dgraph-io/dgraph/v25/x"
)

type allowedMethods map[string]bool

// hasPoormansAuth checks if poorman's auth is required and if so whether the given http request has
// poorman's auth in it or not
func hasPoormansAuth(r *http.Request) bool {
	if worker.Config.AuthToken != "" && subtle.ConstantTimeCompare(
		[]byte(worker.Config.AuthToken), []byte(r.Header.Get("X-Dgraph-AuthToken"))) != 1 {
		return false
	}
	return true
}

func allowedMethodsHandler(allowedMethods allowedMethods, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := allowedMethods[r.Method]; !ok {
			x.AddCorsHeaders(w)
			if r.Method == http.MethodOptions {
				return
			}
			x.SetStatus(w, x.ErrorInvalidMethod, "Invalid method")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// adminAuthHandler does some standard checks for admin endpoints.
// It returns if something is wrong. Otherwise, it lets the given handler serve the request.
func adminAuthHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasPoormansAuth(r) {
			x.AddCorsHeaders(w)
			x.SetStatus(w, x.ErrorUnauthorized, "Invalid X-Dgraph-AuthToken")
			return
		}

		next.ServeHTTP(w, r)
	})
}

func getAdminMux() *http.ServeMux {
	adminMux := http.NewServeMux()
	adminMux.Handle("/admin/schema", adminAuthHandler(http.HandlerFunc(adminSchemaHandler)))
	adminMux.Handle("/admin/schema/validate", schemaValidateHandler())
	adminMux.Handle("/admin/shutdown", allowedMethodsHandler(allowedMethods{http.MethodGet: true},
		adminAuthHandler(http.HandlerFunc(shutDownHandler))))
	adminMux.Handle("/admin/draining", allowedMethodsHandler(allowedMethods{
		http.MethodPut:  true,
		http.MethodPost: true,
	}, adminAuthHandler(http.HandlerFunc(drainingHandler))))
	adminMux.Handle("/admin/config/cache_mb", allowedMethodsHandler(allowedMethods{
		http.MethodGet: true,
		http.MethodPut: true,
	}, adminAuthHandler(http.HandlerFunc(memoryLimitHandler))))
	adminMux.Handle("/admin/subscription/invalidate", allowedMethodsHandler(allowedMethods{
		http.MethodPost: true,
	}, http.HandlerFunc(adminSubscriptionInvalidateHandler)))
	return adminMux
}

func schemaValidateHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sch := readRequest(w, r)
		w.Header().Set("Content-Type", "application/json")

		// ?check=references asks for the check a release makes before it deploys anything:
		// the required references a delete can leave with nothing. It reads the schema and
		// calls nothing, where a load tries out the expressions that call lambda, so it can
		// be asked while the lambda of the release is not out yet. It does not say that the
		// schema loads. The answer names the check, so that a caller can tell it from the
		// answer of an alpha that does not know the option.
		var err error
		switch check := r.URL.Query().Get("check"); check {
		case "":
			if err = admin.SchemaValidate(string(sch)); err == nil {
				w.WriteHeader(http.StatusOK)
				x.SetStatus(w, "success", "Schema is valid")
				return
			}
		case "references":
			if err = admin.SchemaRequiredReferences(string(sch)); err == nil {
				w.WriteHeader(http.StatusOK)
				x.SetStatus(w, "success", "No required reference can be left with nothing")
				return
			}
		default:
			err = fmt.Errorf("unknown check %q: the only one is references", check)
		}

		w.WriteHeader(http.StatusBadRequest)
		errs := strings.Split(strings.TrimSpace(err.Error()), "\n")
		x.SetStatusWithErrors(w, x.ErrorInvalidRequest, errs)
	})
}

func drainingHandler(w http.ResponseWriter, r *http.Request) {
	enableStr := r.URL.Query().Get("enable")

	enable, err := strconv.ParseBool(enableStr)
	if err != nil {
		x.SetStatus(w, x.ErrorInvalidRequest,
			"Found invalid value for the enable parameter")
		return
	}

	gqlReq := &schema.Request{
		Query: `
		mutation draining($enable: Boolean) {
		  draining(enable: $enable) {
			response {
			  code
			}
		  }
		}`,
		Variables: map[string]interface{}{"enable": enable},
	}
	if resp := resolveWithAdminServer(gqlReq, r, adminServer); len(resp.Errors) != 0 {
		x.SetStatus(w, resp.Errors[0].Message, "draining mode request failed.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	x.Check2(w.Write([]byte(fmt.Sprintf(`{"code": "Success",`+
		`"message": "draining mode has been set to %v"}`, enable))))
}

func shutDownHandler(w http.ResponseWriter, r *http.Request) {
	gqlReq := &schema.Request{
		Query: `
		mutation {
			shutdown {
				response {
					code
				}
			}
		}`,
	}

	if resp := resolveWithAdminServer(gqlReq, r, adminServer); len(resp.Errors) != 0 {
		x.SetStatus(w, resp.Errors[0].Message, "Shutdown failed.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	x.Check2(w.Write([]byte(`{"code": "Success", "message": "Server is shutting down"}`)))
}

func memoryLimitHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		memoryLimitGetHandler(w, r)
	case http.MethodPut:
		memoryLimitPutHandler(w, r)
	}
}

func memoryLimitPutHandler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	memoryMB, err := strconv.ParseFloat(string(body), 64)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	gqlReq := &schema.Request{
		Query: `
		mutation config($cacheMb: Float) {
		  config(input: {cacheMb: $cacheMb}) {
			response {
			  code
			}
		  }
		}`,
		Variables: map[string]interface{}{"cacheMb": memoryMB},
	}
	resp := resolveWithAdminServer(gqlReq, r, adminServer)

	if len(resp.Errors) != 0 {
		w.WriteHeader(http.StatusBadRequest)
		x.Check2(fmt.Fprint(w, resp.Errors[0].Message))
		return
	}
	w.WriteHeader(http.StatusOK)
}

func memoryLimitGetHandler(w http.ResponseWriter, r *http.Request) {
	gqlReq := &schema.Request{
		Query: `
		query {
		  config {
			cacheMb
		  }
		}`,
	}
	resp := resolveWithAdminServer(gqlReq, r, adminServer)
	if len(resp.Errors) != 0 {
		x.SetStatus(w, resp.Errors[0].Message, "Get cache_mb failed")
		return
	}
	var data struct {
		Config struct {
			CacheMb float64
		}
	}
	x.Check(json.Unmarshal(resp.Data.Bytes(), &data))

	if _, err := fmt.Fprintln(w, data.Config.CacheMb); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func adminSubscriptionInvalidateHandler(w http.ResponseWriter, r *http.Request) {
	// SPIKE: a message between the alphas of a cluster. Where the cluster has an ACL
	// secret it is taken only when signed with it (subscription/peer_auth.go).
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !subscription.VerifyPeerMessage(body, r.Header.Get(subscription.PeerSignatureHeader)) {
		http.Error(w, "not a message from an alpha of this cluster", http.StatusUnauthorized)
		return
	}
	var msg subscription.InvalidationMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	broker := subscription.GetBroker()
	if msg.FromHere() {
		// our own message, sent back by our own broadcast: it was handled when published
	} else if msg.ForgetTenant {
		// another alpha deleted or renamed a namespace
		if msg.HasNamespace {
			x.ForgetTenant(msg.Namespace)
		}
	} else if clusterBroker, ok := broker.(*subscription.NativeClusterBroker); ok {
		// what another alpha committed: forget what it can have changed, and let the
		// subscriptions here hear of it
		if msg.Writes != nil && msg.HasNamespace {
			resolve.NotePeerWrites(msg.Namespace, msg.Writes)
		}
		clusterBroker.PublishLocally(&msg)
	} else {
		_ = broker.Publish(r.Context(), &msg)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"success"}`))
}

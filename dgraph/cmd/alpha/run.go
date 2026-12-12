/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 */

package alpha

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	_ "net/http/pprof" // http profiler
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/golang/glog"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/zpages"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip" // grpc compression
	"google.golang.org/grpc/health"
	hapi "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/dgraph-io/badger/v4"
	"github.com/dgraph-io/dgo/v250/protos/api"
	"github.com/dgraph-io/dgraph/v25/audit"
	"github.com/dgraph-io/dgraph/v25/dgraph/cmd/mcp"
	"github.com/dgraph-io/dgraph/v25/edgraph"
	"github.com/dgraph-io/dgraph/v25/graphql/admin"
	"github.com/dgraph-io/dgraph/v25/graphql/resolve"
	"github.com/dgraph-io/dgraph/v25/graphql/subscription"
	"github.com/dgraph-io/dgraph/v25/posting"
	"github.com/dgraph-io/dgraph/v25/schema"
	"github.com/dgraph-io/dgraph/v25/tok"
	"github.com/dgraph-io/dgraph/v25/worker"
	"github.com/dgraph-io/dgraph/v25/x"
	_ "github.com/dgraph-io/gqlparser/v2/validator/rules" // make gql validator init() all rules
	"github.com/dgraph-io/ristretto/v2/z"
)

var (
	bindall bool

	// used for computing uptime
	startTime = time.Now()

	// Alpha is the sub-command invoked when running "dgraph alpha".
	Alpha x.SubCommand

	// need this here to refer it in admin_backup.go
	adminServer admin.IServeGraphQL
	initDone    uint32
)

func init() {
	Alpha.Cmd = &cobra.Command{
		Use:   "alpha",
		Short: "Run Dgraph Alpha database server",
		Long: `
A Dgraph Alpha instance stores the data. Each Dgraph Alpha is responsible for
storing and serving one data group. If multiple Alphas serve the same group,
they form a Raft group and provide synchronous replication.
`,
		Run: func(cmd *cobra.Command, args []string) {
			defer x.StartProfile(Alpha.Conf).Stop()
			run()
		},
		Annotations: map[string]string{"group": "core"},
	}
	Alpha.EnvPrefix = "DGRAPH_ALPHA"
	Alpha.Cmd.SetHelpTemplate(x.NonRootTemplate)

	// If you change any of the flags below, you must also update run() to call Alpha.Conf.Get
	// with the flag name so that the values are picked up by Cobra/Viper's various config inputs
	// (e.g, config file, env vars, cli flags, etc.)
	flag := Alpha.Cmd.Flags()

	// common
	x.FillCommonFlags(flag)
	// --tls SuperFlag
	x.RegisterServerTLSFlags(flag)
	// --encryption and --vault Superflag
	x.RegisterAclAndEncFlags(flag)

	flag.StringP("postings", "p", "p", "Directory to store posting lists.")
	flag.String("tmp", "t", "Directory to store temporary buffers.")

	flag.StringP("wal", "w", "w", "Directory to store raft write-ahead logs.")
	flag.String("export", "export", "Folder in which to store exports.")
	flag.StringP("zero", "z", fmt.Sprintf("localhost:%d", x.PortZeroGrpc),
		"Comma separated list of Dgraph Zero addresses of the form IP_ADDRESS:PORT.")

	// Useful for running multiple servers on the same machine.
	flag.IntP("port_offset", "o", 0,
		"Value added to all listening port numbers. [Internal=7080, HTTP=8080, Grpc=9080]")

	// Custom plugins.
	flag.String("custom_tokenizers", "",
		"Comma separated list of tokenizer plugins for custom indices.")

	flag.Bool("mcp", false, "run MCP server along with alpha.")

	// By default Go GRPC traces all requests.
	grpc.EnableTracing = false

	flag.String("badger", worker.BadgerDefaults, z.NewSuperFlagHelp(worker.BadgerDefaults).
		Head("Badger options (Refer to badger documentation for all possible options)").
		Flag("compression",
			`[none, zstd:level, snappy] Specifies the compression algorithm and
			compression level (if applicable) for the postings directory."none" would disable
			compression, while "zstd:1" would set zstd compression at level 1.`).
		Flag("numgoroutines",
			"The number of goroutines to use in badger.Stream.").
		String())

	// Cache flags.
	flag.String("cache", worker.CacheDefaults, z.NewSuperFlagHelp(worker.CacheDefaults).
		Head("Cache options").
		Flag("size-mb",
			"Total size of cache (in MB) to be used in Dgraph.").
		Flag("percentage",
			"Cache percentages summing up to 100 for various caches (FORMAT: PostingListCache,"+
				"PstoreBlockCache,PstoreIndexCache)").
		Flag("remove-on-update",
			"Dgraph implements a read-through cache (using Ristretto) to optimize query performance. On "+
				"mutation, the new value is first written to disk and then updated in the cache "+
				"before the transaction completes to ensure there are no stale reads during parallel "+
				"transactions. In mutation-heavy use cases, it may be more advantageous to remove "+
				"the cache entry on mutation instead of updating the value, as this executes ~14\\%"+
				"faster on write. The new value will be added to the cache the first time it is "+
				"queried, slightly delaying that read. To use this approach, set the --cache "+
				"remove-on-update flag.").
		String())

	flag.String("raft", worker.RaftDefaults, z.NewSuperFlagHelp(worker.RaftDefaults).
		Head("Raft options").
		Flag("idx",
			"Provides an optional Raft ID that this Alpha would use to join Raft groups.").
		Flag("group",
			"Provides an optional Raft Group ID that this Alpha would indicate to Zero to join.").
		Flag("learner",
			`Make this Alpha a "learner" node. In learner mode, this Alpha will not participate `+
				"in Raft elections. This can be used to achieve a read-only replica.").
		Flag("snapshot-after-entries",
			"Create a new Raft snapshot after N number of Raft entries. The lower this number, "+
				"the more frequent snapshot creation will be. Snapshots are created only if both "+
				"snapshot-after-duration and snapshot-after-entries threshold are crossed.").
		Flag("snapshot-after-duration",
			"Frequency at which we should create a new raft snapshots. Set "+
				"to 0 to disable duration based snapshot.").
		Flag("pending-proposals",
			"Number of pending mutation proposals. Useful for rate limiting.").
		String())

	flag.String("security", worker.SecurityDefaults, z.NewSuperFlagHelp(worker.SecurityDefaults).
		Head("Security options").
		Flag("token",
			"If set, all Admin requests to Dgraph will need to have this token. The token can be "+
				"passed as follows: for HTTP requests, in the X-Dgraph-AuthToken header. For Grpc, "+
				"in auth-token key in the context.").
		Flag("whitelist",
			"A comma separated list of IP addresses, IP ranges, CIDR blocks, or hostnames you wish "+
				"to whitelist for performing admin actions (i.e., --security "+
				`"whitelist=144.142.126.254,127.0.0.1:127.0.0.3,192.168.0.0/16,host.docker.`+
				`internal"). Empty by default, which admits loopback only. This is a network `+
				"location check, NOT authentication: every address in the range can run "+
				"privileged operations without a credential unless you also set token= or enable "+
				"ACL.").
		Flag("anonymous",
			"[full, data, none] What a caller that presents no verified credential may do. "+
				"full (default) leaves authorization to whatever the whitelist, token, and ACL "+
				"settings decide, which is the behavior of every earlier release. data allows "+
				"queries, mutations, commits, and login while denying every administrative "+
				"operation, including schema changes and drops, regardless of the whitelist. "+
				"none additionally denies queries, "+
				"mutations, and commits, leaving only login and the health endpoints. data and "+
				"none require token= or ACL, otherwise no caller can ever be identified.").
		String())

	flag.String("limit", worker.LimitDefaults, z.NewSuperFlagHelp(worker.LimitDefaults).
		Head("Limit options").
		Flag("query-edge",
			"The maximum number of edges that can be returned in a query. This applies to shortest "+
				"path and recursive queries.").
		Flag("normalize-node",
			"The maximum number of nodes that can be returned in a query that uses the normalize "+
				"directive.").
		Flag("mutations",
			"[allow, disallow, strict] The mutations mode to use.").
		Flag("mutations-nquad",
			"The maximum number of nquads that can be inserted in a mutation request.").
		Flag("disallow-drop",
			"Set disallow-drop to true to block drop-all and drop-data operation. It still"+
				" allows dropping attributes and types.").
		Flag("max-pending-queries",
			"Number of maximum pending queries before we reject them as too many requests.").
		Flag("query-timeout",
			"Maximum time after which a query execution will fail. If set to"+
				" 0, the timeout is infinite.").
		Flag("max-retries",
			"Commits to disk will give up after these number of retries to prevent locking the "+
				"worker in a failed state. Use -1 to retry infinitely.").
		Flag("txn-abort-after", "Abort any pending transactions older than this duration."+
			" The liveness of a transaction is determined by its last mutation.").
		Flag("shared-instance", "When set to true, it disables ACLs for non-galaxy users. "+
			"It expects the access JWT to be constructed outside dgraph for non-galaxy users as "+
			"login is denied to them. Additionally, this disables access to environment variables for minio, aws, etc.").
		Flag("type-filter-uid-limit", "TypeFilterUidLimit decides how many elements would be searched directly"+
			" vs searched via type index. If the number of elements are too low, then querying the"+
			" index might be slower. This would allow people to set their limit according to"+
			" their use case.").
		Flag("eq-filter-index-ratio", "How many times dearer reading one value is than one UID of an"+
			" index list, for an eq() in a filter. The filter reads the index when the UIDs to filter"+
			" number at least the estimated size of the index lists divided by this ratio, and reads"+
			" the value of each UID otherwise. 0 uses type-filter-uid-limit, as before this flag.").
		String())

	flag.String("graphql", worker.GraphQLDefaults, z.NewSuperFlagHelp(worker.GraphQLDefaults).
		Head("GraphQL options").
		Flag("introspection",
			"Enables GraphQL schema introspection.").
		Flag("debug",
			"Enables debug mode in GraphQL. This returns auth errors to clients, and we do not "+
				"recommend turning it on for production.").
		Flag("extensions",
			"Enables extensions in GraphQL response body.").
		Flag("poll-interval",
			"The polling interval for GraphQL subscription.").
		Flag("lambda-url",
			"The URL of a lambda server that implements custom GraphQL Javascript resolvers.").
		Flag("default-first",
			"The page size a list in a GraphQL query is given when it asks for none (first). "+
				"0, the default, leaves such a list whole.").
		Flag("max-first",
			"The largest page size (first) a list in a GraphQL query may ask for; a larger one "+
				"is cut to it. 0, the default, sets no limit.").
		Flag("max-records",
			"The most records one GraphQL mutation may take: the records an update, a delete, a "+
				"trash or a restore names with its filter, the records an add is given, and the "+
				"size of a slice. Past it nothing is written and the caller is told to send it in "+
				"parts. It does not apply to the deployment's own services. 0, the default, sets "+
				"no limit.").
		Flag("share-count",
			"Answer a list and the count of the same records (queryX and aggregateX with one "+
				"filter, in one request) with one query, so that the filter and the rules are "+
				"worked out once.").
		String())

	flag.String("cdc", worker.CDCDefaults, z.NewSuperFlagHelp(worker.CDCDefaults).
		Head("Change Data Capture options").
		Flag("file",
			"The path where audit logs will be stored.").
		Flag("kafka",
			"A comma separated list of Kafka hosts.").
		Flag("sasl-user",
			"The SASL username for Kafka.").
		Flag("sasl-password",
			"The SASL password for Kafka.").
		Flag("sasl-mechanism",
			"The SASL mechanism for Kafka (PLAIN, SCRAM-SHA-256 or SCRAM-SHA-512)").
		Flag("ca-cert",
			"The path to CA cert file for TLS encryption.").
		Flag("client-cert",
			"The path to client cert file for TLS encryption.").
		Flag("client-key",
			"The path to client key file for TLS encryption.").
		String())

	flag.String("audit", worker.AuditDefaults, z.NewSuperFlagHelp(worker.AuditDefaults).
		Head("Audit options").
		Flag("output",
			`[stdout, /path/to/dir] This specifies where audit logs should be output to.
			"stdout" is for standard output. You can also specify the directory where audit logs
			will be saved. When stdout is specified as output other fields will be ignored.`).
		Flag("compress",
			"Enables the compression of old audit logs.").
		Flag("encrypt-file",
			"The path to the key file to be used for audit log encryption.").
		Flag("days",
			"The number of days audit logs will be preserved.").
		Flag("size",
			"The audit log max size in MB after which it will be rolled over.").
		String())

	flag.String("feature-flags", worker.FeatureFlagsDefaults, z.NewSuperFlagHelp(worker.FeatureFlagsDefaults).
		Head("Feature flags to enable various experimental features").
		Flag("normalize-compatibility-mode", "configure @normalize response formatting."+
			" 'v20': returns values with repeated key for fields with same alias (same as v20.11)."+
			" For more details, see https://github.com/dgraph-io/dgraph/pull/7639").
		Flag("enable-detailed-metrics", "Enable metrics about disk reads and cache per predicate").
		Flag("log-slow-query-threshold", "Queries that take longer than this threshold will be logged "+
			"with structured fields including trace ID for correlation with distributed traces. "+
			"Disabled by default (0). Note: enabling this logs query text which may contain "+
			"sensitive data; do not enable in deployments with strict data privacy requirements.").
		Flag("partition-namespaces", "SPIKE: treat every non-root namespace as a partition that "+
			"inherits schema, types, tablets and the GraphQL schema from the root namespace.").
		Flag("partition-resolver", "SPIKE: how a request selects a partition. header: the "+
			x.PartitionNsHeader+" header, which is not authenticated (local proofs only). jwt: "+
			"the workspace claim of the JWT declared by the root schema's Dgraph.Authorization, "+
			"looked up in the WorkspaceEntry directory of the root namespace.").
		Flag("partition-claim", "SPIKE: the JWT claim that names the workspace.").
		Flag("partition-dir-ttl", "SPIKE: how long a workspace directory entry is cached.").
		Flag("partition-fast-path", "SPIKE: in a partition, ask the Workspace once whether the "+
			"caller passes its rule, and leave the cascades that end there out of the query.").
		Flag("partition-grants-ttl", "SPIKE: how long that answer is believed. A revoked grant "+
			"keeps working for this long. 0 asks on every request.").
		Flag("partition-group-grants", "SPIKE: with partition-fast-path, ask once which records "+
			"that hold grants (groups, job boards) pass for the caller, and compile cascades "+
			"that end at them against that list.").
		Flag("partition-unsafe", "SPIKE: the unsafe partition settings this alpha is meant to run with, "+
			"comma-separated: header (partition-resolver=header), no-door (jwt resolver without "+
			"partition-door), no-acl (jwt resolver without ACL). An alpha in one of them that does "+
			"not name it does not start.").
		Flag("inline-record-rules", "SPIKE: compile an auth rule that only tests the record's own "+
			"values as a filter on the query, not as a block over every record of the type. "+
			"Does not depend on partition namespaces.").
		Flag("partition-grants-together", "SPIKE: with partition-fast-path, ask the partition every "+
			"question a query can raise about its caller in one read before the query is rewritten, "+
			"and let requests that find the same answers expired wait for one read.").
		Flag("partition-tenant-rules", "SPIKE: with partition-fast-path, ask a rule that only "+
			"tests the record's Workspace once of the Workspace, and leave it out where it holds.").
		Flag("subscription-scope-routing", "SPIKE: after a mutation, run again only the subscriptions "+
			"it can have changed: those in its namespace and, for a type that carries @referenceScope, "+
			"those whose caller holds the same claim. Without it every subscription that mentions the "+
			"type is run again. Does not depend on partition namespaces.").
		Flag("subscription-change-narrowing", "SPIKE: after a mutation, run again only the subscriptions "+
			"whose answer it can have changed: those that hold a record it wrote to, or that a record "+
			"it made or wrote to could now be a row of. Each mutation then says which records it wrote "+
			"to. Only reasons about subscriptions whose rules the partition fast path settled.").
		Flag("partition-door", "SPIKE: with partition-resolver=jwt, refuse a request for a partition "+
			"from a caller the partition's rules show no record that can hold a grant. Covers every "+
			"kind of request, DQL included.").
		Flag("partition-door-ttl", "SPIKE: how long the partition's answer about a token is believed.").
		Flag("partition-discovery", "SPIKE: with partition-resolver=jwt, what a read of a tenant's records does "+
			"when its caller's token names no tenant. open: it is run in the partitions the caller is found in "+
			"(the schema's @foundBy fields), each under its own rules, and the answers are joined. declared: it is "+
			"refused, and only the queries the schema declares with @discovery reach the tenants. Unset: it reads "+
			"the root namespace. The declared queries are answered in every mode.").
		Flag("partition-discovery-ttl", "SPIKE: how long where a caller is found is believed.").
		Flag("partition-new-predicates", "SPIKE: with partition-namespaces, a mutation in a partition "+
			"that names a predicate the template does not have defines it in the template, as a mutation "+
			"defines a new predicate in a namespace of its own. Without it such a mutation is refused.").
		Flag("partition-service-group", "SPIKE: with --acl, the group of the root namespace whose members "+
			"are the deployment's own services. A member may state the claims a request runs under, read and "+
			"write data in every namespace, and make a namespace. It may not alter a schema, drop data, delete "+
			"a namespace or manage ACL users, which stay with the guardians. Unset: only a guardian of the "+
			"root namespace can act as a service.").
		Flag("partition-mutation-grants", "SPIKE: with partition-fast-path, simplify the rules a "+
			"mutation asks as a query's are. Without it mutations run the rules as written.").
		String())

	RegisterFlags(flag)
}

func setupCustomTokenizers() {
	customTokenizers := Alpha.Conf.GetString("custom_tokenizers")
	if customTokenizers == "" {
		return
	}
	for _, soFile := range strings.Split(customTokenizers, ",") {
		tok.LoadCustomTokenizer(soFile)
	}
}

// Parses a comma-delimited list of IP addresses, IP ranges, CIDR blocks, or hostnames
// and returns a slice of []IPRange.
//
// e.g. "144.142.126.222:144.142.126.244,144.142.126.254,192.168.0.0/16,host.docker.internal"
func getIPsFromString(str string) ([]x.IPRange, error) {
	return x.GetIPsFromString(str)
}

func httpPort() int {
	return x.Config.PortOffset + x.PortHTTP
}

func grpcPort() int {
	return x.Config.PortOffset + x.PortGrpc
}

func healthCheck(w http.ResponseWriter, r *http.Request) {
	x.AddCorsHeaders(w)
	var err error

	if _, ok := r.URL.Query()["all"]; ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		// Full identity, not just the access JWT: Health(all) is a capability check,
		// and under a closed --security "anonymous=..." posture a caller presenting
		// only the --security token would otherwise arrive unidentified.
		ctx := x.AttachRequestIdentity(context.Background(), r)
		var resp *api.Response
		if resp, err = (&edgraph.Server{}).Health(ctx, true); err != nil {
			x.SetStatus(w, x.Error, err.Error())
			return
		}
		if resp == nil {
			x.SetStatus(w, x.ErrorNoData, "No health information available.")
			return
		}
		_, _ = w.Write(resp.Json)
		return
	}

	_, ok := r.URL.Query()["live"]
	if !ok {
		if err := x.HealthCheck(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, err = w.Write([]byte(err.Error()))
			if err != nil {
				glog.V(2).Infof("Error while writing health check response: %v", err)
			}
			return
		}
	}

	var resp *api.Response
	if resp, err = (&edgraph.Server{}).Health(context.Background(), false); err != nil {
		x.SetStatus(w, x.Error, err.Error())
		return
	}
	if resp == nil {
		x.SetStatus(w, x.ErrorNoData, "No health information available.")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(resp.Json)
}

func stateHandler(w http.ResponseWriter, r *http.Request) {
	var err error
	x.AddCorsHeaders(w)
	w.Header().Set("Content-Type", "application/json")

	// Full identity, not just the access JWT: State is a capability check. See the
	// note on the /health?all branch above.
	ctx := x.AttachRequestIdentity(context.Background(), r)

	var aResp *api.Response
	if aResp, err = (&edgraph.Server{}).State(ctx); err != nil {
		x.SetStatus(w, x.Error, err.Error())
		return
	}
	if aResp == nil {
		x.SetStatus(w, x.ErrorNoData, "No state information available.")
		return
	}

	if _, err = w.Write(aResp.Json); err != nil {
		x.SetStatus(w, x.Error, err.Error())
		return
	}
}

// storeStatsHandler outputs some basic stats for data store.
func storeStatsHandler(w http.ResponseWriter, r *http.Request) {
	x.AddCorsHeaders(w)
	w.Header().Set("Content-Type", "text/html")
	x.Check2(w.Write([]byte("<pre>")))
	x.Check2(w.Write([]byte(worker.StoreStats())))
	x.Check2(w.Write([]byte("</pre>")))
}

func setupListener(addr string, port int) (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf("%s:%d", addr, port))
}

func serveGRPC(l net.Listener, tlsCfg *tls.Config, closer *z.Closer) {
	defer closer.Done()

	x.RegisterExporters(Alpha.Conf, "dgraph.alpha")

	// Identity resolution runs first so every later interceptor and handler sees
	// the same verified Principal instead of re-parsing the credential. It never
	// rejects — see x.WithResolvedIdentity — so ordering it ahead of audit cannot
	// suppress an audit record.
	unary := []grpc.UnaryServerInterceptor{x.IdentityUnaryInterceptor(), audit.AuditRequestGRPC}
	if zi := ZanzibarUnaryInterceptor(); zi != nil {
		unary = append(unary, zi)
	}
	stream := []grpc.StreamServerInterceptor{x.IdentityStreamInterceptor(), audit.AuditStreamGRPC}
	if zs := ZanzibarStreamInterceptor(); zs != nil {
		stream = append(stream, zs)
	}

	opt := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(x.GrpcMaxSize),
		grpc.MaxSendMsgSize(x.GrpcMaxSize),
		grpc.MaxConcurrentStreams(1000),
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.ChainUnaryInterceptor(unary...),
		grpc.ChainStreamInterceptor(stream...),
	}
	if tlsCfg != nil {
		tlsCfg.NextProtos = []string{"h2"}
		opt = append(opt, grpc.Creds(credentials.NewTLS(tlsCfg)))
	}

	s := grpc.NewServer(opt...)
	api.RegisterDgraphServer(s, &edgraph.Server{})
	hapi.RegisterHealthServer(s, health.NewServer())
	worker.RegisterZeroProxyServer(s)
	RegisterZanzibar(s)

	err := s.Serve(l)
	glog.Errorf("GRPC listener canceled: %v\n", err)
	s.Stop()
}

func setupMcp(baseMux *http.ServeMux, connectionString, url string, readOnly bool) error {
	s, err := mcp.NewMCPServer(connectionString, readOnly)
	if err != nil {
		glog.Errorf("Failed to initialize MCPServer: %v", err)
		return err
	}

	sse := server.NewSSEServer(s,
		server.WithStaticBasePath(url),
	)

	corsHandler := func(w http.ResponseWriter, r *http.Request) {
		x.AddCorsHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		sse.ServeHTTP(w, r)
	}

	baseMux.HandleFunc(url, corsHandler)
	baseMux.HandleFunc(url+"/", corsHandler)
	return nil
}

func buildConnectionString(addr string, port int) string {
	return fmt.Sprintf("dgraph://%s:%d", addr, port)
}

func setupServer(closer *z.Closer, enableMcp bool) {
	go worker.RunServer(bindall) // For pb.communication.
	laddr := "localhost"
	if bindall {
		laddr = "0.0.0.0"
	}

	tlsCfg, err := x.LoadServerTLSConfig(Alpha.Conf)
	if err != nil {
		log.Fatalf("Failed to setup TLS: %v\n", err)
	}

	httpListener, err := setupListener(laddr, httpPort())
	if err != nil {
		log.Fatal(err)
	}

	grpcListener, err := setupListener(laddr, grpcPort())
	if err != nil {
		log.Fatal(err)
	}

	baseMux := http.NewServeMux()
	http.Handle("/", audit.AuditRequestHttp(baseMux))

	http.HandleFunc("/login", loginHandler)
	baseMux.HandleFunc("/query", queryHandler)
	baseMux.HandleFunc("/query/", queryHandler)
	baseMux.HandleFunc("/mutate", mutationHandler)
	baseMux.HandleFunc("/mutate/", mutationHandler)
	baseMux.HandleFunc("/commit", commitHandler)
	baseMux.HandleFunc("/alter", alterHandler)
	baseMux.HandleFunc("/health", healthCheck)
	baseMux.HandleFunc("/state", stateHandler)
	baseMux.HandleFunc("/debug/jemalloc", x.JemallocHandler)
	http.DefaultServeMux.Handle("/debug/z", zpages.NewTracezHandler(zpages.NewSpanProcessor()))

	// TODO: Figure out what this is for?
	http.HandleFunc("/debug/store", storeStatsHandler)

	introspection := x.Config.GraphQL.GetBool("introspection")

	// Global Epoch is a lockless synchronization mechanism for graphql service.
	// It's is just an atomic counter used by the graphql subscription to update its state.
	// It's is used to detect the schema changes and server exit.
	// It is also reported by /probe/graphql endpoint as the schemaUpdateCounter.

	// Implementation for schema change:
	// The global epoch is incremented when there is a schema change.
	// Polling goroutine acquires the current epoch count as a local epoch.
	// The local epoch count is checked against the global epoch,
	// If there is change then we terminate the subscription.

	// Implementation for server exit:
	// The global epoch is set to maxUint64 while exiting the server.
	// By using this information polling goroutine terminates the subscription.
	globalEpoch := make(map[uint64]*uint64)
	e := new(uint64)
	atomic.StoreUint64(e, 0)
	globalEpoch[x.RootNamespace] = e
	var mainServer admin.IServeGraphQL
	var gqlHealthStore *admin.GraphQLHealthStore
	// Do not use := notation here because adminServer is a global variable.
	mainServer, adminServer, gqlHealthStore = admin.NewServers(introspection,
		globalEpoch, closer)
	baseMux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		// Strict here because this handler routes by the resolved namespace: it sets
		// the resolver header that selects which namespace's GraphQL schema serves
		// the request, so a token it cannot resolve must be refused rather than
		// quietly served the root namespace's. A request with no token still
		// resolves to the root namespace — see x.ResolveTenantHTTPStrict.
		//
		// Two limits, neither of which this closes. The strict variant only rejects a
		// token that was *presented* and could not be resolved, and its "was one
		// presented" probe reads the ACL accessJwt channel, so an installed
		// non-ACL resolver is not covered. And the graphql-ws subscription handler
		// routes by the same header while still using the lenient resolver.
		namespace, err := x.ResolveTenantHTTPStrict(r)
		if err != nil {
			admin.WriteErrorResponse(w, r, err)
			return
		}
		// A partition is served by the template's compiled GraphQL schema and
		// resolvers; only the namespace its DQL runs in differs, and that comes
		// from the request context, not from this header.
		schemaNs := x.TemplateNamespace(namespace)
		r.Header.Set("resolver", strconv.FormatUint(schemaNs, 10))
		if err := admin.LazyLoadSchema(schemaNs); err != nil {
			admin.WriteErrorResponse(w, r, err)
			return
		}
		mainServer.HTTPHandler().ServeHTTP(w, r)
	})

	baseMux.Handle("/probe/graphql", graphqlProbeHandler(gqlHealthStore, globalEpoch))

	baseMux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("resolver", "0")
		// We don't need to load the schema for all the admin operations.
		// Only a few like getUser, queryGroup require this. So, this can be optimized.
		namespace, err := x.ResolveTenantHTTP(r)
		if err != nil {
			admin.WriteErrorResponse(w, r, err)
			return
		}
		if x.IsPartitionNamespace(namespace) {
			// The admin API acts on the cluster and on the template's schema. A
			// request attributed to a partition has no business with either.
			admin.WriteErrorResponse(w, r, fmt.Errorf(
				"the admin API is not available to partition namespace %d", namespace))
			return
		}
		if err := admin.LazyLoadSchema(namespace); err != nil {
			admin.WriteErrorResponse(w, r, err)
			return
		}
		allowedMethodsHandler(allowedMethods{
			http.MethodGet:     true,
			http.MethodPost:    true,
			http.MethodOptions: true,
		}, adminAuthHandler(adminServer.HTTPHandler())).ServeHTTP(w, r)
	})
	baseMux.Handle("/admin/", getAdminMux())

	addr := fmt.Sprintf("%s:%d", laddr, httpPort())
	glog.Infof("Bringing up GraphQL HTTP API at %s/graphql", addr)
	glog.Infof("Bringing up GraphQL HTTP admin API at %s/admin", addr)

	baseMux.Handle("/", http.HandlerFunc(homeHandler))
	baseMux.Handle("/ui/keywords", http.HandlerFunc(keywordHandler))

	// Initialize the servers.
	x.ServerCloser.AddRunning(3)
	go serveGRPC(grpcListener, tlsCfg, x.ServerCloser)

	if enableMcp {
		if err := setupMcp(baseMux, buildConnectionString(laddr, grpcPort()), "/mcp", false); err != nil {
			log.Fatal(err)
		}
		if err := setupMcp(baseMux, buildConnectionString(laddr, grpcPort()), "/mcp-ro", true); err != nil {
			log.Fatal(err)
		}
	}

	serverHandler := x.SanitizedDefaultServeMux()
	go x.StartListenHttpAndHttps(httpListener, tlsCfg, x.ServerCloser, serverHandler)

	go func() {
		defer x.ServerCloser.Done()

		<-x.ServerCloser.HasBeenClosed()
		// TODO - Verify why do we do this and does it have to be done for all namespaces.
		e = globalEpoch[x.RootNamespace]
		atomic.StoreUint64(e, math.MaxUint64)

		// Stops grpc/http servers; Already accepted connections are not closed.
		if err := grpcListener.Close(); err != nil {
			glog.Warningf("Error while closing gRPC listener: %s", err)
		}
		if err := httpListener.Close(); err != nil {
			glog.Warningf("Error while closing HTTP listener: %s", err)
		}
	}()

	glog.Infoln("gRPC server started.  Listening on port", grpcPort())
	glog.Infoln("HTTP server started.  Listening on port", httpPort())

	atomic.AddUint32(&initDone, 1)
	// Audit needs groupId and nodeId to initialize audit files
	// Therefore we wait for the cluster initialization to be done.
	for {
		if x.HealthCheck() == nil {
			x.Check(audit.InitAuditorIfNecessary(worker.Config.Audit))
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	x.ServerCloser.Wait()
}

func run() {
	// keeping this flag for backward compatibility
	_ = z.NewSuperFlag(Alpha.Conf.GetString("telemetry")).
		MergeAndCheckDefault(x.TelemetryDefaults)

	bindall = Alpha.Conf.GetBool("bindall")
	cache := z.NewSuperFlag(Alpha.Conf.GetString("cache")).MergeAndCheckDefault(
		worker.CacheDefaults)
	totalCache := cache.GetInt64("size-mb")
	x.AssertTruef(totalCache >= 0, "ERROR: Cache size must be non-negative")

	cachePercentage := cache.GetString("percentage")
	removeOnUpdate := cache.GetBool("remove-on-update")
	cachePercent, err := x.GetCachePercentages(cachePercentage, 3)
	x.Check(err)
	postingListCacheSize := (cachePercent[0] * (totalCache << 20)) / 100
	pstoreBlockCacheSize := (cachePercent[1] * (totalCache << 20)) / 100
	pstoreIndexCacheSize := (cachePercent[2] * (totalCache << 20)) / 100

	cacheOpts := fmt.Sprintf("blockcachesize=%d; indexcachesize=%d; ",
		pstoreBlockCacheSize, pstoreIndexCacheSize)
	bopts := badger.DefaultOptions("").FromSuperFlag(worker.BadgerDefaults + cacheOpts).
		FromSuperFlag(Alpha.Conf.GetString("badger"))
	security := z.NewSuperFlag(Alpha.Conf.GetString("security")).MergeAndCheckDefault(
		worker.SecurityDefaults)
	anonymous, err := x.ParseAnonymousPosture(security.GetString("anonymous"))
	x.Check(err)
	conf := audit.GetAuditConf(Alpha.Conf.GetString("audit"))

	x.Config.Limit = z.NewSuperFlag(Alpha.Conf.GetString("limit")).MergeAndCheckDefault(
		worker.LimitDefaults)

	enableMcp := Alpha.Conf.GetBool("mcp")

	opts := worker.Options{
		PostingDir:      Alpha.Conf.GetString("postings"),
		WALDir:          Alpha.Conf.GetString("wal"),
		CacheMb:         totalCache,
		CachePercentage: cachePercentage,
		RemoveOnUpdate:  removeOnUpdate,

		MutationsMode:      worker.AllowMutations,
		AuthToken:          security.GetString("token"),
		Audit:              conf,
		ChangeDataConf:     Alpha.Conf.GetString("cdc"),
		TypeFilterUidLimit: x.Config.Limit.GetUint64("type-filter-uid-limit"),
		EqFilterIndexRatio: x.Config.Limit.GetUint64("eq-filter-index-ratio"),
	}

	keys, err := x.GetEncAclKeys(Alpha.Conf)
	x.Check(err)

	if keys.AclSecretKey != nil {
		opts.AclJwtAlg = keys.AclJwtAlg
		opts.AclSecretKey = keys.AclSecretKey
		opts.AclSecretKeyBytes = keys.AclSecretKeyBytes
		// the alphas of the cluster sign what they tell one another with it
		subscription.SetPeerSecret(func() []byte { return []byte(worker.Config.AclSecretKeyBytes) })
		opts.AccessJwtTtl = keys.AclAccessTtl
		opts.RefreshJwtTtl = keys.AclRefreshTtl
		glog.Info("ACL secret key loaded successfully.")
	}

	abortDur := x.Config.Limit.GetDuration("txn-abort-after")
	switch strings.ToLower(x.Config.Limit.GetString("mutations")) {
	case "allow":
		opts.MutationsMode = worker.AllowMutations
	case "disallow":
		opts.MutationsMode = worker.DisallowMutations
	case "strict":
		opts.MutationsMode = worker.StrictMutations
	default:
		glog.Error(`--limit "mutations=<mode>;" must be one of allow, disallow, or strict`)
		os.Exit(1)
	}

	worker.SetConfiguration(&opts)

	ips, err := getIPsFromString(security.GetString("whitelist"))
	x.Check(err)

	tlsClientConf, err := x.LoadClientTLSConfigForInternalPort(Alpha.Conf)
	x.Check(err)
	tlsServerConf, err := x.LoadServerTLSConfigForInternalPort(Alpha.Conf)
	x.Check(err)

	raft := z.NewSuperFlag(Alpha.Conf.GetString("raft")).MergeAndCheckDefault(worker.RaftDefaults)
	x.WorkerConfig = x.WorkerOptions{
		TmpDir:              Alpha.Conf.GetString("tmp"),
		ExportPath:          Alpha.Conf.GetString("export"),
		ZeroAddr:            strings.Split(Alpha.Conf.GetString("zero"), ","),
		Raft:                raft,
		WhiteListedIPRanges: ips,
		StrictMutations:     opts.MutationsMode == worker.StrictMutations,
		AclEnabled:          keys.AclSecretKey != nil,
		AbortOlderThan:      abortDur,
		StartTime:           startTime,
		Security:            security,
		Anonymous:           anonymous,
		TLSClientConfig:     tlsClientConf,
		TLSServerConfig:     tlsServerConf,
		AclJwtAlg:           keys.AclJwtAlg,
		AclPublicKey:        keys.AclPublicKey,
		Audit:               opts.Audit != nil,
		Badger:              bopts,
	}
	x.WorkerConfig.Parse(Alpha.Conf)

	// The built-in authenticator: ACL's access JWT, plus the --security auth token as
	// an identity rather than a boolean check. Installed before ConfigureIdentity so a
	// deployment can compose with or replace it; see edgraph.PresharedAuthenticator.
	x.SetAuthenticator(edgraph.PresharedAuthenticator())

	// Install deployment-specific authentication and authorization now: the config
	// is parsed, and nothing is serving yet. A misconfiguration here is fatal, which
	// is why it runs before any listener rather than lazily on the first request.
	ConfigureIdentity()

	// The --security "anonymous=..." floor goes on last, so that it wraps whatever
	// policy ConfigureIdentity installed rather than being replaced by it. Under the
	// shipped anonymous=full this installs nothing.
	edgraph.EnforceAnonymousPosture(anonymous)

	// Set the directory for temporary buffers.
	z.SetTmpDir(x.WorkerConfig.TmpDir)

	x.WorkerConfig.EncryptionKey = keys.EncKey

	setupCustomTokenizers()
	x.Config.PortOffset = Alpha.Conf.GetInt("port_offset")

	// Deliberately this late. It has to follow ConfigureIdentity, because a
	// deployment authenticator changes who can be identified, and it has to follow
	// the port offset, because the warning names the HTTP port.
	builtinIdentity := x.AuthenticatorName() == edgraph.PresharedAuthenticator().Name()
	for _, msg := range securityWarnings(anonymous, security.GetString("whitelist"), ips,
		opts.AuthToken, keys.AclSecretKey != nil, builtinIdentity, httpPort()) {
		glog.Warning(msg)
	}
	x.Config.LimitMutationsNquad = int(x.Config.Limit.GetInt64("mutations-nquad"))
	x.Config.LimitQueryEdge = x.Config.Limit.GetUint64("query-edge")
	x.Config.BlockClusterWideDrop = x.Config.Limit.GetBool("disallow-drop")
	x.Config.LimitNormalizeNode = int(x.Config.Limit.GetInt64("normalize-node"))
	x.Config.QueryTimeout = x.Config.Limit.GetDuration("query-timeout")
	x.Config.MaxRetries = x.Config.Limit.GetInt64("max-retries")
	x.Config.SharedInstance = x.Config.Limit.GetBool("shared-instance")

	x.Config.GraphQL = z.NewSuperFlag(Alpha.Conf.GetString("graphql")).MergeAndCheckDefault(
		worker.GraphQLDefaults)
	x.Config.GraphQLDebug = x.Config.GraphQL.GetBool("debug")
	resolve.SetPageLimits(int(x.Config.GraphQL.GetInt64("default-first")), int(x.Config.GraphQL.GetInt64("max-first")))
	resolve.SetShareCount(x.Config.GraphQL.GetBool("share-count"))
	resolve.SetMutationLimit(int(x.Config.GraphQL.GetInt64("max-records")))
	if x.Config.GraphQL.GetString("lambda-url") != "" {
		graphqlLambdaUrl, err := url.Parse(x.Config.GraphQL.GetString("lambda-url"))
		if err != nil {
			glog.Errorf("unable to parse --graphql lambda-url: %v", err)
			return
		}
		if !graphqlLambdaUrl.IsAbs() {
			glog.Errorf("expecting --graphql lambda-url to be an absolute URL, got: %s",
				graphqlLambdaUrl.String())
			return
		}
	}
	edgraph.Init()

	// feature flags
	featureFlagsConf := z.NewSuperFlag(Alpha.Conf.GetString("feature-flags")).MergeAndCheckDefault(
		worker.FeatureFlagsDefaults)
	x.Config.NormalizeCompatibilityMode = featureFlagsConf.GetString("normalize-compatibility-mode")
	enableDetailedMetrics := featureFlagsConf.GetBool("enable-detailed-metrics")
	x.WorkerConfig.SlowQueryLogThreshold = featureFlagsConf.GetDuration("log-slow-query-threshold")
	if featureFlagsConf.GetBool("subscription-change-narrowing") {
		subscription.EnableChangeNarrowing()
	}
	if featureFlagsConf.GetBool("subscription-scope-routing") {
		subscription.EnableScopeRouting()
		glog.Infof("SPIKE: subscription changes are routed by scope")
	}
	if featureFlagsConf.GetBool("inline-record-rules") {
		resolve.EnableInlineRecordRules()
		glog.Infof("SPIKE: auth rules that only test the record are compiled as filters")
	}
	if featureFlagsConf.GetBool("partition-namespaces") {
		x.SetPartitionNamespaces(true)
		if group := featureFlagsConf.GetString("partition-service-group"); group != "" {
			if group == x.SuperAdminId {
				glog.Fatalf("partition-service-group cannot be %q: the services' group is the one that is not the guardians", group)
			}
			x.SetServiceGroup(group)
			glog.Infof("SPIKE: members of the root namespace's group %q act as the deployment's services", group)
		}
		if featureFlagsConf.GetBool("partition-new-predicates") {
			x.SetPartitionNewPredicates(true)
			glog.Infof("SPIKE: a predicate first named by a mutation in a partition is defined in the template")
		}
		// The settings that leave a tenant's data open are refused unless each is named:
		// an alpha does not come up with one of them because a flag was left out.
		//   header   the namespace is whatever a header of the request says
		//   no-door  with the jwt resolver, any caller with a token enters any tenant,
		//            and only the schema's rules stand between them and its records
		//   no-acl   with the jwt resolver and ACL off, a caller's token runs DQL in
		//            its tenant, where no rule applies
		unsafe := map[string]bool{}
		for _, u := range strings.Split(featureFlagsConf.GetString("partition-unsafe"), ",") {
			if u = strings.TrimSpace(u); u != "" {
				unsafe[u] = true
			}
		}
		mustName := func(what, why string) {
			if !unsafe[what] {
				glog.Fatalf("partition namespaces: %s. If that is meant (a test stack), say so with "+
					"--feature-flags \"partition-unsafe=%s\" (comma-separated with any others)", why, what)
			}
			glog.Warningf("SPIKE: partition namespaces run UNSAFE (%s): %s", what, why)
		}
		switch resolver := featureFlagsConf.GetString("partition-resolver"); resolver {
		case "jwt":
			if !featureFlagsConf.GetBool("partition-door") {
				mustName("no-door", "partition-door is off, so any caller with a token enters any tenant")
			}
			if keys.AclSecretKey == nil {
				mustName("no-acl", "ACL is off, so a caller's token can run DQL in its tenant with no rules")
			}
			claim := featureFlagsConf.GetString("partition-claim")
			admin.InstallJWTTenantResolver(claim, featureFlagsConf.GetDuration("partition-dir-ttl"))
			glog.Infof("SPIKE: partition namespaces are on; the namespace comes from the %q "+
				"claim of the root schema's auth JWT", claim)
			if featureFlagsConf.GetBool("partition-door") {
				admin.EnablePartitionDoor(featureFlagsConf.GetDuration("partition-door-ttl"))
				glog.Infof("SPIKE: a partition is entered only by a caller who holds something in it")
			}
		case "acl":
			// The built-in resolver: the namespace is the one in Dgraph's own ACL
			// access token, as on any multi-tenant cluster. Needs --acl.
			glog.Infof("SPIKE: partition namespaces are on; the namespace comes from the ACL access token")
		case "header":
			mustName("header", "partition-resolver is header, so a request names its own namespace")
			x.SetTenantCredentialAttacher(x.AttachPartitionNs)
			x.SetTenantResolver(x.PartitionHeaderResolver)
			glog.Warningf("SPIKE: partition namespaces are on; the namespace comes from the "+
				"unauthenticated %s header", x.PartitionNsHeader)
		default:
			glog.Fatalf("unknown partition-resolver %q: use header, jwt or acl", resolver)
		}
		resolve.SetPartitionDiscovery(featureFlagsConf.GetString("partition-discovery"),
			featureFlagsConf.GetDuration("partition-discovery-ttl"))
		if mode := featureFlagsConf.GetString("partition-discovery"); mode != "" && mode != "false" {
			glog.Infof("SPIKE: partition discovery is %q for a read that names no tenant", mode)
		}
		if featureFlagsConf.GetBool("partition-fast-path") {
			resolve.EnablePartitionGrants(featureFlagsConf.GetDuration("partition-grants-ttl"),
				featureFlagsConf.GetBool("partition-group-grants"), featureFlagsConf.GetBool("partition-tenant-rules"),
				featureFlagsConf.GetBool("partition-grants-together"))
			glog.Infof("SPIKE: workspace-level grants are on for partition namespaces")
			if featureFlagsConf.GetBool("partition-mutation-grants") {
				resolve.EnablePartitionGrantsForMutations()
				glog.Infof("SPIKE: mutations take the partition fast path too")
			}
		}
	}

	x.PrintVersion()
	glog.Infof("x.Config: %+v", x.Config)
	glog.Infof("x.WorkerConfig: %+v", x.WorkerConfig)
	glog.Infof("worker.Config: %+v", worker.Config)

	worker.InitServerState()
	worker.InitTasks()

	// Posting will initialize index which requires schema. Hence, initialize
	// schema before calling posting.Init().
	schema.Init(worker.State.Pstore)
	posting.Init(worker.State.Pstore, postingListCacheSize, removeOnUpdate)
	posting.SetEnabledDetailedMetrics(enableDetailedMetrics)
	defer posting.Cleanup()

	worker.Init(worker.State.Pstore)

	// setup shutdown os signal handler
	sdCh := make(chan os.Signal, 3)

	defer func() {
		signal.Stop(sdCh)
		close(sdCh)
	}()
	// sigint : Ctrl-C, sigterm : kill command.
	signal.Notify(sdCh, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		var numShutDownSig int
		for range sdCh {
			closer := x.ServerCloser
			select {
			case <-closer.HasBeenClosed():
			default:
				closer.Signal()
			}
			numShutDownSig++
			glog.Infoln("Caught Ctrl-C. Terminating now (this may take a few seconds)...")

			switch {
			case atomic.LoadUint32(&initDone) < 2:
				// Forcefully kill alpha if we haven't finish server initialization.
				glog.Infoln("Stopped before initialization completed")
				os.Exit(1)
			case numShutDownSig == 3:
				glog.Infoln("Signaled thrice. Aborting!")
				os.Exit(1)
			}
		}
	}()

	updaters := z.NewCloser(2)
	go func() {
		worker.StartRaftNodes(worker.State.WALstore, bindall)
		atomic.AddUint32(&initDone, 1)

		// initialization of the admin account can only be done after raft nodes are running
		// and health check passes
		edgraph.InitializeAcl(updaters)
		edgraph.RefreshACLs(updaters.Ctx())
		edgraph.SubscribeForAclUpdates(updaters)
	}()

	// Graphql subscribes to alpha to get schema updates. We need to close that before we
	// close alpha. This closer is for closing and waiting that subscription.
	adminCloser := z.NewCloser(1)

	setupServer(adminCloser, enableMcp)
	glog.Infoln("GRPC and HTTP stopped.")

	// This might not close until group is given the signal to close. So, only signal here,
	// wait for it after group is closed.
	updaters.Signal()

	worker.BlockingStop()
	glog.Infoln("worker stopped.")

	adminCloser.SignalAndWait()
	glog.Infoln("adminCloser closed.")

	audit.Close()

	worker.State.Dispose()
	glog.Info("worker.State disposed.")

	updaters.Wait()
	glog.Infoln("updaters closed.")

	glog.Infoln("Server shutdown. Bye!")
}

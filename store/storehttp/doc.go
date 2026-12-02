// Package storehttp is the store's wire form (ADR 0024, item 9; ADR 0026):
// [NewHandler] serves any [store.Store] over HTTP under /v1/, and
// [NewClient] returns a [Client] that is itself a store.Store (and a
// [store.Telemetry]) over that handler. The conformance suite
// (store/storetest) runs against the client over the memory and file stores, so
// the wire proves the same contract as the store behind it.
//
// A host serves the handler behind its own authentication, all but
// healthz, which a load balancer probes without credentials, and decides
// each call with an [Authorizer], which sees the call's operation and the
// instance, run and namespaces it concerns ([Call]):
//
//	h, err := storehttp.NewHandler(pg, storehttp.HandlerOptions{
//		Authorizer: storehttp.AuthorizerFunc(func(ctx context.Context, c storehttp.Call) error {
//			return tokenFrom(ctx).Allows(c) // the host's rule
//		}),
//		Logger: logger,
//	})
//	mux.Handle("/v1/", authenticate(h))
//	mux.Handle("GET /v1/healthz", h) // health answers without authentication
//
// and a worker reaches it with its credentials in the HTTP client:
//
//	s, err := storehttp.NewClient("https://morris.internal/store", storehttp.ClientOptions{HTTPClient: authed})
//
// # Routes
//
// One route per store method, each instance, run or namespace a path
// segment (every byte outside ALPHA, DIGIT, "-", "_" and "~" percent-encoded,
// "." included), object keys and prefixes and the run query in the query
// string:
//
//	POST   /v1/instances/{instance}/commit          Commit (JSON, or multipart/mixed with artifacts)
//	POST   /v1/instances/{instance}/claim           Claim
//	POST   /v1/instances/{instance}/heartbeat       Heartbeat
//	POST   /v1/instances/{instance}/release         Release
//	POST   /v1/instances/{instance}/triggers        EnqueueTrigger
//	DELETE /v1/instances/{instance}/triggers/{id}   RemoveTrigger
//	POST   /v1/instances/{instance}/runs            CreateRun
//	POST   /v1/runs/{run}/cancel                    RequestCancel
//	GET    /v1/runs/{run}/cancel                    CancelRequest
//	GET    /v1/instances/{instance}/ownership       Ownership
//	GET    /v1/instances/{instance}/active-run      ActiveRun
//	GET    /v1/instances/{instance}/run-by-trigger/{trigger}   RunByTrigger
//	GET    /v1/instances/{instance}/triggers        Triggers
//	GET    /v1/instances/{instance}/runs            Runs (?after=&status=&limit=&newest=)
//	GET    /v1/instances/{instance}/checkpoints/latest   LatestCheckpoint
//	GET    /v1/instances/{instance}/checkpoints/{seq}    Checkpoint
//	GET    /v1/instances/{instance}/artifacts/{digest}   Artifact (raw bytes, streamed from a store.ArtifactOpener)
//	PUT    /v1/instances/{instance}/artifacts/{digest}   Upload (?owner=&epoch=; raw bytes, streamed to a store.Uploader)
//	GET    /v1/runs/{run}                           Run
//	GET    /v1/runs/{run}/entries                   Entries (?after=)
//	GET    /v1/namespaces/{namespace}/object        Object (?key=)
//	GET    /v1/namespaces/{namespace}/objects       ListObjects (?prefix=)
//	GET    /v1/claimable                            Claimable
//	POST   /v1/events                               AppendEvents
//	GET    /v1/runs/{run}/events                    Events (?after=)
//	GET    /v1/runs/{run}/status                    agent.Status
//	GET    /v1/instances/{instance}/status          agent.InstanceStatus
//	GET    /v1/healthz                              health, not authorized
//
// # Uploads
//
// A store that accepts uploads ([store.Uploader], such as the Postgres
// store with a blob backend; ADR 0028) takes artifact content ahead of
// the commit that links it, streamed, so neither side needs a whole
// artifact in memory. healthz reports it as artifact_upload. The client
// uploads every artifact at or above [ClientOptions].UploadThreshold
// that way and sends it in the commit as uploaded, without a part; if
// the server's sweep removed the upload first, the commit conflicts and
// the client uploads again and retries. The upload is fenced and
// authorized as [OpUploadArtifact] with the fence in its query, bounded by
// [HandlerOptions].MaxUploadBytes rather than MaxBodyBytes.
//
// The client reads artifact_upload from healthz once and caches only a
// healthy server's answer (store "ok"). [Client.Uploads], which the
// runtime asks before holding a publication in memory (ADR 0029),
// answers true, uncached, while healthz fails or reports its store
// unavailable, so the caller uploads and sees the server's failure
// instead of holding the content whole; Commit, whose content is
// already in memory, sends it in the commit then. [Client.Upload] sends
// nothing until healthz has said the server accepts uploads (an
// unanswered healthz is [ErrUnavailable]), so an ErrInvalid from the
// server always refuses that upload. A handler whose store
// is an [UploadsProber] that cannot tell (a Client whose server did not
// answer, or a host's store forwarding one) answers healthz 503
// unavailable without artifact_upload, so no client behind it caches a
// guess.
//
// Bodies are the store's own JSON types, wrapped in an envelope only where a
// method takes or returns more than one value. The handler decodes request
// bodies strictly (exact keys, no repeats, no trailing data); the client
// ignores response fields it does not know, so a server may add some within
// /v1/.
//
// # Errors
//
// An error response is {"class", "message", "request_id"}, with a conflict's
// kind, operation and current version for a conflict. The message is fixed
// per class: the store's text never crosses the wire, because it may name
// other instances and runs; the handler logs it with the request ID. On the
// client every class arrives as the store returned it ([RemoteError]
// unwraps to it), a refusal as [ErrForbidden] (definite, wrapping
// store.ErrInvalid) and a server that could not answer as [ErrUnavailable]
// (indeterminate). A 200 is believed only with the handler's request ID
// and media type, and a call that returns nothing only on the handler's
// {"applied": true}. Anything else is indeterminate. The client never
// retries: the host rereads before retrying (ADR 0003, item 14). The one
// exception is a commit's put_artifact conflict on content the client
// uploaded (see Uploads), retried three attempts in all; every other
// error is returned unretried.
package storehttp

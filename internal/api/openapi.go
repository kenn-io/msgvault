package api

import (
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/kit/humaschema"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/store"
)

// APISchemaVersion is the version stamped into the OpenAPI document
// (info.version). It tracks the HTTP wire contract, not the binary build
// version, so clients can reason about compatibility independently of releases.
//
// An additive change needs no bump unless an older server would widen results or
// actions (for example, by ignoring a new filter), which takes the next minor. A
// breaking change, including a change in what an existing route or field means,
// takes the next major.
// Record each bump with a summary in internal/api/testdata/api-version-contracts.
// See docs/development.md#api-schema-version-maintenance. Do not add entries here.
//
// 1.1.0: GET /api/v1/cli/search no longer blocks on the FTS completeness
// probe/backfill; it returns immediately and reports background index work in
// the additive index_state field ("checking"/"building"). Clients older than
// this field ignore it and see results without a completeness caveat during
// that window — the same exposure GET /api/v1/search has always had. Additive
// (minor bump): the major-version compatibility gate stays at 1.
//
// 1.2.0: adds the deletion staging endpoints — POST /api/v1/deletions
// (server-side Gmail-ID resolution, dry-run preview), GET /api/v1/deletions
// (list staged manifests by status), and DELETE /api/v1/deletions/{id}
// (cancel a pending/in-progress manifest). Additive (minor bump): the
// major-version compatibility gate stays at 1.
//
// 1.3.0: GET /api/v1/search/deep accepts the additive scope=body parameter
// and echoes that scope in successful body-only responses. Those responses
// carry ID-keyed body_contexts selected by the active FTS backend while the
// existing messages element schema remains stable. Omitted scope keeps the
// existing composite search contract.
// Additive (minor bump): the major-version compatibility gate stays at 1.
//
// 1.4.0: vector/hybrid search adds offset pagination, has_more, and opt-in
// scored chunk matches. Additive (minor bump): existing summary-only callers
// retain their request and response behavior.
//
// 1.5.0 adds source IDs to message summaries, source filters and capability
// echoes to fast search, and the search_scope/source filters plus capability
// echoes to total statistics. The echoes let remote clients fail closed when
// a released older daemon ignores an additive request filter.
// Additive (minor bump): the major-version compatibility gate stays at 1.
//
// 1.6.0 adds the browser-session login, bootstrap, and logout routes. Existing
// API-key security remains the documented scheme for protected API routes;
// cookie authentication is an additive same-origin browser mechanism.
// 1.7.0 adds optimistic, secret-redacting browser settings reads and writes.
//
// 1.8.0 adds daemon-owned shared Saved View CRUD with schema-versioned
// canonical definitions and revision ETags.
//
// 1.9.0 adds finite analytical exploration, grouping, selection preflight,
// visible-row lexical match counts, and bounded attachment-fact operations.
//
// 1.10.0 adds filtered semantic-index coverage and explicit coverage states.
//
// 1.11.0 adds attachment-accurate analytical grouping for the Files workspace.
// 1.13.0 adds contextual People and Domain summaries with search authority.
// 1.14.0 adds path-scoped People and Domain file search routes. Their identity
// scope is server-owned narrowing applied after canonical search resolution.
// 1.15.0 adds deletion-manifest detail, exact reviewed-selection deletion
// staging, and server-owned source-sync and selection-action capabilities.
// 1.16.0 adds exact server-authorized browser action targets and truthful
// nullable source-run status fields.
// 1.18.0 makes task mutations retry-stable, adds configured-project task
// search and explicit outbound metadata disclosure, and expands cache states.
// 1.19.0 adds POST /api/v1/relationships: reciprocity-weighted, time-decayed
// ranking of counterparts over resolved identity clusters, with an
// identity_revision cursor authority alongside the existing cache revision.
// 1.20.0 adds POST /api/v1/relationships/{id}/timeline: one counterpart's
// modality-neutral interaction timeline, with chat messages grouped into
// local-day bursts. {id} accepts any member of the counterpart's identity
// cluster and the response echoes the resolved canonical_id.
// 1.21.0 adds POST /api/v1/identity/links and POST /api/v1/identity/unlinks:
// idempotent participant-link mutations that report the new identity
// revision and whether the synchronous Parquet identity-dataset refresh that
// follows succeeded (cache_state: ready|stale). Also adds the additive
// cache_state field to the existing CLI identity add/remove responses.
// 1.22.0 adds optional start/end (RFC3339, UTC, half-open [start, end)) query
// params to GET /api/v1/conversations/{id}. When present, the window and the
// before/after counts are scoped to the range; an anchor outside the range is
// a 400 (conversation_anchor_outside_range) rather than the default full-
// conversation window. Additive (minor bump): omitting the params preserves
// the existing full-conversation behavior.
// 1.23.0 makes GET /api/v1/people/{id} (the analytical participant detail,
// /api/v1/participants/{id} since 2.0.0) cluster-aware: PersonIdentifier adds
// participant_id, and PersonSummary adds an additive cluster field
// (canonical_id, member_ids, edges) populated only when the requested
// participant is linked to at least one other participant. Identifiers on a
// linked participant's detail span every cluster member instead of just the
// requested ID. Additive (minor bump): unlinked participants and existing
// callers that ignore the new fields see no behavior change.
// 1.24.0 adds the additive counterpart_participant_id field to EntryRow: the
// smallest participant ID on the entry that is not the archive owner, with
// owners resolved through the same cluster-aware canon Relationships ranking
// uses. It is omitted/null when the owner set is unknown (no
// owner_participants rows) or every participant on the entry is the owner.
// Additive (minor bump): existing callers that ignore the field see no
// behavior change.
// 1.25.0 adds the entry_key field to FileMetadataResponse: the canonical
// explore entry key of the attachment's containing item, built with the same
// chat/message classification the explore listings render, so file deep
// links can select a listed entry exactly. Additive (minor bump): existing
// callers that ignore the field see no behavior change.
// 1.26.0 adds the search_deletion_scope field to explore, groups, and
// preflight responses: semantic and hybrid searches declare that an
// unrestricted deletion context was narrowed to active messages (vector
// indexes cover only live rows). Additive (minor bump): existing callers
// that ignore the field see no behavior change.
// 1.27.0 bounds GET /api/v1/conversations/{id} responses: inline message
// bodies are capped by a cumulative uncompressed-body budget (the anchor's
// body is always inlined). Messages beyond the budget carry the additive
// body_omitted flag with empty body fields and an intact snippet; clients
// fetch those bodies individually via GET /api/v1/messages/{id}. The
// store-backed single-message path now also returns body_html. Additive
// (minor bump): typical threads still inline every body, and existing
// callers that ignore the flag see empty bodies only on threads that would
// previously have produced unbounded responses.
// 1.28.0 adds the additive read_only field to Setting: settings marked
// read_only (currently vector.embeddings.api_key_env) are visible over HTTP
// but can only be changed by editing config.toml on the daemon host, and
// PATCH /api/v1/settings continues to reject updates to them. Clients use
// the flag to render such settings as non-editable and exclude them from
// atomic updates. Additive (minor bump): existing callers that ignore the
// field see no behavior change.
// 1.29.0 adds GET /api/v1/content/remote-image: an SSRF-hardened proxy the
// browser uses to load consented remote mail images. The daemon validates
// the URL (http/https, no credentials, hostname gate), rejects private or
// reserved destinations, resolves DNS itself and validates every answer,
// dials only the validated address (re-validating each bounded redirect
// hop), and enforces an image/* content type and a 10 MiB body cap. The
// browser therefore never contacts sender-controlled hosts directly.
// Additive (minor bump): the major-version compatibility gate stays at 1.
// 1.30.0 changes /api/v1/content/remote-image from GET (url query parameter)
// to POST with a required JSON body {"url": "..."}. POST makes the proxy an
// unsafe method for browsers, so the session CSRF machinery (same-origin
// Origin check plus X-Csrf-Token) applies and a sibling-origin <img> embed
// can no longer trigger authenticated outbound fetches. The response
// (image bytes) is unchanged. The endpoint shipped in 1.29.0 and had no
// released non-browser consumers, so this replaces the GET form outright.
// 1.31.0 adds the optional group_key field to POST /api/v1/explore/groups:
// when set, the response contains only the group whose key equals it exactly
// (any rank), and total_count reports the matched-row count (0 or 1). Clients
// use it to hydrate a selected group without paging the ranked listing.
// Additive (minor bump): omitting the field preserves the ranked listing.
// 1.32.0 adds durable person profiles: promote an observed participant
// cluster (201 on creation, 200 on idempotent re-promotion), list/get stable
// profiles, update the display-name override and delete a profile with
// revision-tag optimistic concurrency, and surface the covering profile on
// the /people/{id} analytical detail (/participants/{id} since 2.0.0).
// 1.33.0 adds provider-neutral single-meeting ingestion with strict request
// schemas and idempotent create/update responses.
// 1.34.0 adds GET /api/v1/messages/changes: a keyset feed over the
// content_changed_at watermark that lets a consumer re-read the messages whose
// content changed since its last poll, including hidden and source-deleted
// rows. Position is carried by an opaque cursor a client stores and sends back;
// timestamps in the page are serialised with full sub-second precision. An
// empty page echoes the requested cursor so an idle consumer holds its place,
// except that a cursor above the server clock is clamped down to the commit
// bound, or echoed unchanged if the server has not yet established one. The
// cursor is bound to the archive that issued it: an unreadable token, one from a
// cursor format this build does not speak, and one issued against a different
// archive are each rejected with 400 invalid_cursor rather than read as the
// beginning of the archive. It is not signed, so a well-formed cursor naming
// this archive is accepted whoever built it. Stores that cannot answer the
// watermark query, or cannot identify their archive, report 503
// feature_unavailable. Additive (minor bump): a new path only.
// 1.35.0 adds the portable attribute registry and typed person attributes:
// attribute-definition list/get/create/patch/delete with ETag/If-Match
// optimistic concurrency, and person attribute list/set/clear with
// value-level provenance, retained history, and dry-run previews.
// Additive (minor bump): the major-version compatibility gate stays at 1.
// 1.36.0 resolves source-scoped identity filters on relationship ranking and
// timeline routes, and adds a typed terminal error variant to CLI identity
// discovery NDJSON streams. Additive (minor bump): existing progress/result
// events and relationship requests without identity filters are unchanged.
// 1.37.0 adds typed structured-person profile read, patch, and history routes,
// plus an open communication-service catalog. Additive (minor bump): existing
// person and source-identity routes keep their current contracts.
// 1.38.0 adds authenticated raw access to inline person-profile media bytes.
// Additive (minor bump): existing profile metadata and patch contracts are
// unchanged, and URI-only media remains metadata-only.
// 1.39.0 adds typed temporal person relationships: relationship-type CRUD,
// one canonical edge with endpoint-aware presentation, optimistic PATCH and
// delete operations, and unresolved RELATED review listing. Additive (minor
// bump): existing endpoints and response fields are unchanged.
// 1.40.0 adds organization profiles, employment history, and their typed
// attribute, projection, and lifecycle routes.
// 1.41.0 adds list, accept, and reject routes for reviewable identity match
// candidates. Additive (minor bump): existing person, source-identity, and
// meeting-import routes keep their current contracts.
// 1.42.0 adds the dated activity and daily-note route families. Existing
// profile, meeting, media, and other API contracts remain unchanged.
// 1.43.0 adds structured analytical-cache readiness responses, including the
// transient building state, to cache-dependent coverage and detail routes.
// Additive (minor bump): existing success responses remain unchanged.
// 1.44.0 adds dedicated extracted-document search and status routes. Additive
// (minor bump): existing message, file, profile, media, and activity routes are
// unchanged.
// 2.0.0 separates observed participant analytics under /participants from
// durable curated people under /people and removes the ambiguous old routes.
// 2.1.0 adds portable attribute sensitivity metadata and per-person tracking,
// and reports this version as api_schema_version on authenticated
// /api/v1/health so remote CLI clients can verify compatibility on connect.
// 2.2.0 adds participant-scoped file search responses and direction controls.
// Additive (minor bump): the archive-wide file routes are unchanged.
// 2.3.0 bounds organization profile replacements to 200 structured values and
// 32 MiB of logical inline media, and documents the resulting 413 response.
// 2.4.0 adds exact source selection to CLI sync and deletion transports. CLI
// clients check this version before asking a daemon to perform a scoped sync.
// 2.5.0 adds durable-person attachment retrieval across metadata, document,
// and visual lanes while keeping participant references compatible.
// 2.6.0 adds protected semantic search over durable curated people. Ranked
// results contain only the durable person root and semantic score; person
// projection text and raw profile details remain internal.
// Additive (minor bump): existing person and participant routes are unchanged.
// 2.7.0 adds exact structured sender, recipient, domain, label, source, date,
// time-period, and attachment filters to vector and hybrid search. Stats also
// report the text-vector message-type scope for compatible search clients.
// Additive (minor bump): existing unfiltered searches are unchanged.
// 2.8.0 adds CardDAV account setup, book roles, publication, conflict, and
// sync routes. Passwords are request-only and never appear in responses.
// 2.9.0 adds reversible person merge/split mutations, merge history, snapshot
// inspection, and merge-candidate decisions. Mutations require strong person
// revision tags; merge and split also require retry-stable Idempotency-Key
// headers.
// 2.10.0 adds graph-relative relationship temperatures to participant summaries
// and a timezone-aware person/year relationship calendar endpoint.
// Additive (minor bump): existing relationship and participant routes retain
// their request and response behavior.
// 2.11.0 adds bounded person fact catalog, evidence, evidence-status, claim,
// decision, and pin diagnostics plus direct pin replacement. It adds no
// candidate, review, accept, or reject workflow.
// Additive (minor bump): existing person, participant, relationship, calendar,
// and CardDAV routes are unchanged.
// 2.12.0 adds deletion_scope=active|deleted|any to GET /api/v1/cli/search.
// Omission preserves the active-only default. Additive (minor bump): existing
// clients continue to receive the same result population.
// 2.13.0 makes deduplicate planning use an explicit, version-gated backfill
// confirmation protocol. It also adds GET /api/v1/people/directory: a paginated,
// lexical, non-sensitive Directory view of promoted durable people. The legacy
// unpaginated GET /api/v1/people response remains unchanged.
// 2.14.0 adds exact case-insensitive List-ID filtering to analytics, deletion,
// and vector/hybrid search MessageFilter routes, and includes nullable list_id
// values in the message change feed. Remote clients must require this version
// before sending list_id because older compatible daemons ignore unknown query
// parameters and could widen a scoped request. It also adds the person network,
// operation history, CardDAV status and run-history reads, the self-describing
// Settings catalog, stable-name person enrichment provider updates, and
// write-only provider credential endpoints. It replaces the CardDAV publication
// and conflict response shapes with bounded projections that omit raw vCards and
// resource hrefs so those responses cannot expose private contact data or
// infrastructure identifiers. That shape change lands inside the unreleased 2.x
// line: nothing after the released 1.36.0 contract has shipped yet, so it does
// not open a new major version.
// Existing filtered target requests are unchanged.
// 2.15.0 adds POST /api/v1/cli/repair-message with a dedicated request and
// streaming event contract for Gmail snapshot repair and audit operations.
// Additive (minor bump): existing CLI routes and clients remain unchanged.
// 2.16.0 adds complete MessageFilter parameters to total statistics and adds
// result totals and statistics to deep search. Search-aware deletion query
// parameters introduced with these TUI contracts are also covered by 2.16.0.
// It also adds authenticated asynchronous historical import jobs at
// POST /api/v1/imports and GET /api/v1/imports/{job_id}. Existing synchronous
// CLI sync routes and source-status responses are unchanged.
// 2.17.0 adds repeated/comma-separated source_ids to aggregate and message
// filter routes, plus applied_source_ids echoes. Clients can therefore fail
// closed when an older daemon ignores an additive source scope instead of
// widening the result to all sources. Text search also accepts source_id
// and confirms it with applied_source_id.
// 2.18.0 adds deletable_count to selection preflight and matched/skipped
// counts to deletion staging. Query staging accepts the deletable subset of
// mixed selections; clients can disclose that subset before confirmation.
// 2.19.0 extends operation history with durable invocation lanes, date bounds,
// filter-bound pagination, fixed error codes, supported actions, and related
// status identifiers. These Operations response changes remain within the
// unreleased 2.x contract.
// 2.20.0 adds the "last time we talked" person brief: the current version, the
// version history, owner rejection, manual generation, and the brief enrollment
// opt-in at /api/v1/people/{id}/brief*. A brief version reports its
// renderer_policy, and each sentence carries evidence_ordinals naming the
// entries of that version's evidence list the sentence cites. Additive (minor
// bump): every existing person route and response is unchanged.
// 2.21.0 adds POST /api/v1/saved-views/{id}/run, which executes a Saved View
// through the Explore surface its definition selects, and narrows the Saved
// View schema enums to the executable version-1 vocabulary the store already
// enforces. POST /api/v1/explore/files gains search_deletion_scope so file
// pages declare a semantic narrowing the same way entry and group pages do.
// Saved View responses include incompatibility_reason for invalid definitions.
// Additive (minor bump): existing Saved View and Explore routes are unchanged.
// 2.22.0 adds the optional rfc822_message_id to CLI message detail responses.
// 2.23.0 adds `section` on settings in sectioned groups, `sections` on those
// groups, and `validation.format` and `validation.off`. `minimum` and
// `maximum` keep covering every accepted value, so clients that ignore `off`
// still accept a stored off value. The daemon stops emitting the sync,
// logging, activity, and backup groups but keeps them in the enum.
// Additive (minor bump): existing settings routes are unchanged.
// 2.24.0 adds Google Contacts authorization endpoints and optional provider
// and oauth_app fields to CardDAV account setup. Password-based CardDAV
// requests retain their existing meaning.
// 2.25.0 adds the CardDAV publication review flow: GET
// /api/v1/carddav/publications/{person_id}/preview returns the exact vCard a
// publication would send plus an approval token, and POST
// /api/v1/carddav/publications/{person_id}/approve approves that token. Conflict
// previews require explicit keep_local resolution afterward; other previews
// publish on approval. Oversized previews return 413.
// Publication responses gain inference_review_required, and publishing a person
// whose inferred facts changed since the last approval fails with 409
// carddav_inference_review_required. Additive (minor bump): existing CardDAV
// routes are unchanged.
// 2.26.0 adds optional web_url metadata to message result schemas.
// 2.27.0 adds deterministic meeting context, archived action-item listing,
// and duration metrics with exact direct or Explore scope. Additive (minor
// bump): meeting import and every existing route retain their behavior.
// 2.28.0 adds optional text_enabled and visual_enabled facts to authenticated
// vector health. Existing health and search routes keep their behavior.
// 2.29.0 adds required took_ms and timings fields to vector and hybrid
// /api/v1/search responses. timings reports query embedding, retrieval, and
// hydration latency. Additive (minor bump): existing search fields are unchanged.
// 2.30.0 adds Kata availability and person agenda reads, creation, linking,
// list placement, and unlinking. Each task links to one person; reads expose
// canonical person identity and whether the bounded open-task list is truncated.
// 2.31.0 adds analytics query freshness, accepted cache-build jobs, and a
// cache-build status endpoint, plus archive-only SQL for MCP. Existing query
// requests remain valid.
// 2.32.0 adds frozen sender keys to agent-token source views and optional
// sender selections to owner token issuance.
// 2.33.0 adds GET /api/v1/cli/message/original (a message's original MIME
// and provenance) and GET /api/v1/cli/message/thread (a complete,
// chronological conversation listing with original-MIME availability).
// Additive (minor bump): existing routes are unchanged.
// 2.34.0 adds optional display_name to person promotion requests and seeds
// newly created profiles from observed participant cluster names by default.
// Existing person edits, clears, and idempotent re-promotion are preserved.
// 2.35.0 adds scope_escalation_source_type to staged-deletion plans so local
// CLI clients can authorize Microsoft Graph mail before starting the worker.
// 3.0.0 replaces unguarded identity decisions with review-token routes and adds consented identity scoring.
// 3.1.0 adds opt-in calendar event control and availability queries.
// 3.2.0 adds counts_pending to CLI account listing for callers that opt in by
// header while the first count refresh runs.
// 3.3.0 adds POST /api/v1/telemetry/events for web UI usage events. Additive (minor bump).
// 3.4.0 adds Kata issues that quote exact message and file evidence, the
// microsoft CardDAV provider, microsoft_authorization_required and
// microsoft_contact_too_large.
// 3.5.0 adds the account: and received: search operators.
// 3.6.0 adds GET /api/v1/messages/{id}/recordings for live audio and transcript coverage.
// 3.7.0 adds scoped lexical transcript search at GET /api/v1/media/search.
// 3.8.0 adds reader credentials, HTTP 409 for ambiguous raw references, and HTTP 413 for remote read limits.
// 3.9.0 adds source-scoped agent read permissions, optional expires_at, and GET /api/v1/agent-tokens/self.
// 3.10.0 adds person UID lookup and exposes current vCard UIDs and CardDAV
// bindings on person and directory responses.
// 3.11.0 adds structured account scopes, the explore account filter, the virtual account catalog on /cli/accounts, GET /api/v1/media/search/status, participant_id to media search, source filename, title and date to media search results, and optional conversation_title to message detail.
// 3.12.0 adds Kata source lookup and issue evidence context.
// 3.13.0 adds Docbank transcript evidence.
// 3.14.0 adds resumable paused source syncs to operation history.
// 3.14.0 adds filename: filters, optional include_snippet/match_snippet context,
// attachment names/counts, and hybrid_available on CLI search responses.
// 3.15.0 adds native Gmail label, IMAP keyword, and Microsoft Graph category
// reads and delta updates.
// 3.16.0 adds authenticated implementation-only MCP capability discovery.
// 3.17.0 adds bounded opt-in filename suggestions, including person scope.
// 3.18.0 adds optional related_message_id to message detail and conversation windows.
// 3.19.0 adds pipe OR in full-text search queries.
// 3.20.0 adds read-only durable contact candidates and archived messaging routes.
// 3.21.0 adds message embedding coverage and live batch diagnostics.
// 3.22.0 adds account aliases, source lifecycle fields, account merging, and
// owner source-maintenance requests. Existing source identifiers and account
// requests remain valid.
// 3.23.0 adds the Docbank attachment mirror routes, receipts and status states.
// 3.24.0 adds authenticated streamed Muesli recording imports.
// 3.25.0 adds archived chat discovery ranked by the best matching name or title.
// 3.26.0 adds bounded search-aware deletion resolution with an explicit
// max_results cap and matched_count for skipped matches.
// 3.27.0 adds optional attachment text results and recording errors in media search.
// 3.28.0 adds the typed calendar projection to calendar event message details.
// 3.29.0 adds literal address filtering to the durable people Directory.
// 3.30.0 adds the stored hidden_text_present flag to message details and search rows.
// 3.31.0 adds literal OR warnings to full-text search responses.
// 3.32.0 adds scheduled-work queue times and CardDAV scheduler activity.
// 3.33.0 adds the read-only person tier preview and explanation routes.
// 3.34.0 adds answered-call counts to person tier signals.
// 3.35.0 adds archived calendar occurrence listing.
// 3.36.0 adds stored plaintext range counts to document indexing status.
// 3.37.0 omits first_at and last_at on person summaries with no sent or received messages, and returns participants with no sent or received messages instead of 404.
// 3.38.0 adds exact sender and To participant identities to conversation windows
// and canonical entry-kind filters to analytical requests.
// 3.39.0 adds the optional account to staged deletion list summaries.
// 3.40.0 adds timezone-aware daily message grouping and sent_only group filtering.
// It also filters participant timelines to events and meetings attended by the owner.
// 3.41.0 adds body_text for a single message's stored plain-text body, which can be generated from HTML and is empty when no plain text is stored; conversation windows leave it unset.
// Older servers omit body_text; body keeps its HTML fallback.
// 3.42.0 adds iMessage participant and attachment-size limits to settings.
// 3.43.0 adds receiver-reported sender authentication to single-message reads.
// 3.44.0 adds owner-only open-loop routes and done, snooze, and reopen decisions.
// 3.45.0 adds sender labels to message and file search rows.
// 3.46.0 adds measured CLI full-text pagination and semantic ranking cap overflow.
// 3.47.0 adds retry hints to CLI and fast search.
// 3.48.0 adds owner-only local message search activation and progress.
// 3.49.0 adds verification.read for revealing detected verification content in delegated reads.
// 3.50.0 adds provider-neutral message import.
// 3.51.0 adds attachment processing outcomes and worker errors.
// 4.0.0 removes local document commands, search, status, and operation lanes.
// Docbank owns document processing.
// 4.1.0 adds recorded names, saved contacts, and reconciled addresses to merge-list and detail responses,
// registered service labels to current contact points, and identity keys to observations.
// 4.2.0 adds attachment retrieval modes, coverage, and degradations to media search.
// 5.0.0 makes file list and suggestion content availability nullable when storage has not been checked.
// 5.1.0 adds keyed group overviews, time-group item totals, saved view schema 3, and saved view run timezones.
// 5.2.0 adds open Kata issue search and optional task search queries.
// 5.3.0 adds the IMAP authentication method to CLI accounts.
// 5.4.0 allows native tag reads for source-deleted messages.
// 5.5.0 adds source account matching repair.
// 5.6.0 adds a refresh-only identity cache operation.
// 5.7.0 adds first archived appearance to person contact state.
// 5.8.0 advertises structured person-profile routes to MCP.
// 5.9.0 adds meeting records.
// 5.10.0 adds owner meeting link decisions.
// 5.11.0 adds meeting link suggestions.
// 5.12.0 adds owner-only email family lookup.
// 5.13.0 adds fact decision outcomes, evidence filtering, and a person fact summary.
// 5.14.0 adds each decision's submitted claim value to its history row.
// 5.15.0 applies media search mode to recordings and reports their actual mode and degradations.
// 5.16.0 adds standalone person creation at POST /api/v1/people/create.
// 5.17.0 adds person, source, conversation and incoming filters to the message change feed.
// 5.18.0 adds Directory cadence filters, ordering, presets and coverage.
// 5.19.0 adds message export at GET /api/v1/cli/messages/export.
// 5.20.0 adds message_type to file details.
// 5.21.0 adds a browser tab title to message details.
// 5.22.0 adds person attribute value selection by ordinal.
// 5.23.0 rejects invalid person display names with a client error.
// 5.24.0 adds CardDAV participant binding preview, reconciliation, undo, and sync conflict counts to run history.
// 5.25.0 admits read-only Gmail inventory diagnostics through the generic CLI runner.
// 5.26.0 adds if_exists=return and structured match details to person creation.
// 5.27.0 supports vector and hybrid search under a source scope.
// 5.28.0 serves CLI account counts from stored per-source totals, so account
// listings no longer return stale, as_of, or counts_pending.
// 5.29.0 fails backup freeze begin with backup_readers_busy when daemon archive readers do not stop.
// 5.30.0 allows Kit and Vertex visual embedding settings.
// 5.31.0 adds the Kit text embedding format setting.
// 5.32.0 accepts include:cold in lexical message search to include Cold rooms.
// 5.33.0 adds the refresh_labels option to CLI full sync.
// 5.36.0 adds the read-only doctor fts check to the daemon CLI runner.
// 5.37.0 adds mail sign-in and source-scoped imports.
// 5.38.0 adds daemon restart and a Settings instance ID.
// 5.39.0 adds Microsoft contacts device authorization.
// 5.40.0 adds mail account sync settings.
// 5.41.0 reports sources that keep failing to sync in health and source status.
// 5.42.0 adds mode=auto with opportunistic FTS fallback to GET /api/v1/search.
// 5.43.0 reports the shared embedding server in local search status.
// 5.44.0 adds collection membership lookup and empty semantic collection scopes.
// 5.45.0 lists .mbox and .pst files in Downloads at GET /api/v1/mail-files.
// 5.46.0 adds accelerator and phase timings to GET /api/v1/search/similar and structured search deadline details on 503 search errors.
// 5.47.0 adds paged person brief history and enrollment state to MCP-facing routes.
// 5.48.0 adds organization-scoped people discovery and organization alias lookup.
// 5.49.0 adds Gmail and whole-chat Beeper archive actions and incoming sender restrictions.
// 5.50.0 adds scoped-agent calendar event reads.
// 5.51.0 rejects CardDAV mutations during archive upgrade with carddav_paused_for_upgrade.
// 5.52.0 admits Telegram account, chat listing, and sync commands through the generic CLI runner.
// 5.53.0 reports Beeper re-anchor-required sources as unscheduled and rejects sync triggers with 409 Conflict.
// 5.54.0 adds temporary event states, quotes, and exact-source sentence citations to person briefs.
// 5.55.0 lists the people sweep CLI contract in MCP capabilities.
// 5.56.0 adds owner-only Hex meeting imports and optional separate recording track uploads.
// 5.57.0 admits search.read agent grants to the message change feed for their granted sources.
// 5.58.0 adds provider Inbox and read filters to Explore and saved views.
// 5.59.0 adds CardDAV approval state fencing and retained-connection reads.
// 5.60.0 adds unresolved mail by cause to source status.
// 5.61.0 adds PST import omissions to source status: folders and attachments_too_large causes, from_pst, and imports_need_attachments.
// 5.62.0 includes Discord package skips in the source summary.
// 5.66.0 adds SRT and WebVTT subtitle exports for meeting context.
// 5.74.0 adds sender class and exact-mailbox relationship fields to single-message reads.
// 5.78.0 adds person fact kinds and evidence freshness.
// 5.79.0 adds exact-mailbox relationship ceilings to single-person and observed-participant reads.
// 5.85.0 adds draft lint warnings, --strict, and --validate-only previews to the draft commands of the CLI runner.
// 5.86.0 adds owner-only opt-in native MCP Events subscription routes.
// 5.87.0 adds Google Contacts sign-in through the daemon's loopback callback.
// 5.88.0 adds person_id, cadence and last_contact_channel to relationship rows, and cadence filters to POST /api/v1/relationships.
// 5.89.0 adds owner-only contact delivery policy read and write routes.
// 5.91.0 admits owner-only physical attachment verification through the CLI runner.
// 5.92.0 admits source github sync through the generic CLI runner and adds GitHub schedule settings.
// 5.93.0 admits the owner-only message send command to the CLI runner.
// 5.94.0 binds a person brief rejection to an optional version.
// 5.95.0 reports saved search provider startup and retry status.
// 5.97.0 adds visibility filters for person fact evidence and pin writes.
// 5.98.0 adds GET /api/v1/timeline for bounded day, relationship, and anchor views.
// 5.99.0 adds owner-only GET /api/v1/people/{ref}/card for bounded cited person cards.
// 5.100.0 accepts an IMAP server URL with a dotless host when adding an account.
// 5.101.0 separates unschedulable sources from degraded health.
// 5.102.0 adds owner-only local message purge planning and execution endpoints for CLI use.
// 5.103.0 adds Telegram sync settings and Telegram chat lists, with usernames.
// 5.104.0 adds conversation presentation and counterpart labels to explore.
// 5.105.0 admits person create --github through the generic CLI runner.
// 5.106.0 validates local Kata discovery when enabling it without an address.
// 5.107.0 adds activity_pending to Timeline responses.
// 5.108.0 adds imported transactional records and related message links.
// 5.111.0 adds run IDs and cancellation for CLI runs and reports interrupted mail imports.
// 5.112.0 adds the built-in visual search provider to settings.
// 5.113.0 lets entry exploration and Saved Views sort oldest first (occurred_at asc).
// 5.114.0 adds explicit Gmail History recovery to CLI sync.
// 5.115.0 adds attachment counts to message summaries.
// 5.117.0 explains why CardDAV address book role changes were refused.
// 5.118.0 reports Gmail sources that need a sign-in and lets the Web UI reconnect them.
// 5.119.0 refuses calendar conflict checks that name fewer than two calendars.
// 5.120.0 adds structured To, Cc, and Bcc recipients to message summaries and details.
// 5.121.0 shows field labels and recorded values for person merge review candidates.
// 5.122.0 lets Explore entry pages change size between requests and return up to 5,000 rows.
// 5.123.0 includes task owner emails and written deadlines on person cards.
// 5.124.0 exposes observed participant addresses in people summaries.
// 5.125.0 includes all-day dates in Explore and calendar metadata in conversations.
// 5.126.0 lets CLI search and stats select one exact source by ID.
// 5.127.0 adds the telegram.media and telegram.max_media_mb settings.
// 5.128.0 validates attachments_only and hide_deleted consistently across message filters.
// 5.129.0 adds the sender's participant ID to activity entries.
// 5.130.0 reports multiple deletion accounts during Explore preflight.
// 5.131.0 reports in visual status whether the built-in model runs locally.
// 5.132.0 reports matched and skipped counts when staging deletions by message ID.
// 5.133.0 marks people list rows whose saved profile covers another row.
// 5.134.0 preserves fractional seconds in message summaries and details.
// 5.135.0 tells users how to grant missing provider consent for person briefs.
// 5.136.0 accepts visual builds without upload consent only for the built-in model.
// 5.137.0 adds reply_to_message_id to single-message reads when the reply parent is visible to the caller.
// 5.138.0 explains how to resolve multiple CardDAV cards linked to one person.
// 5.139.0 requires message.read for delegated replies and withholds sign-in codes from delegated draft output.
// 5.140.0 requires calendar.event.read for delegated message and thread reads of calendar events.
// 5.141.0 reports the agent tokens that an account merge ends.
// 5.142.0 adds conversation_scope to Explore and saved views, with entry counts for each saved ID.
// 5.143.0 lists earlier raw versions of edited messages in message details.
// 5.144.0 reports successful deletions in failed batches and allows cancelling them.
// 5.145.0 rejects saved views when an account filter matches no existing source.
// 5.146.0 adds PATCH /api/v1/cli/collections to rename a collection in place.
// 5.147.0 adds group_by=conversation to CLI, metadata and body search.
// 5.148.0 includes the source conversation ID in message details and filters similar messages by source ID.
// 5.149.0 lets text aggregates and stats take the drill-down filters.
// 5.150.0 adds account and email domain rules to delivery policies.
// 5.151.0 adds optional chat handle publication for the CardDAV write target.
// 5.152.0 adds CardDAV book publication policies.
// 5.153.0 adds draft status, replies, edits, reactions, and file names to message reads.
// 5.154.0 adds sort=date|relevance to CLI search.
// 5.155.0 marks sources retired by a merge in source status and CLI accounts.
// 6.0.0 returns top-level DuckDB decimals from both SQL query endpoints as JSON numbers.
// It also keeps the first date of a calendar series when a later occurrence is used to change its time.
const APISchemaVersion = "6.0.0"

// OpenAPIDocument builds the API schema from the same Huma route registration
// used by the daemon. It binds no socket and needs no database.
func OpenAPIDocument() *huma.OpenAPI {
	doc := baseOpenAPIDocument(false)
	hardenSourceStatusPublicSchemas(doc)
	hardenEmbeddingStatusSchemas(doc, false)
	hardenPersonCardSchemas(doc, false)
	relaxResponseAdditionalProperties(doc)
	hardenOperationSchemas(doc)
	return doc
}

func openAPIClientDocument() *huma.OpenAPI {
	doc := baseOpenAPIDocument(true)
	hardenSourceStatusClientSchemas(doc)
	hardenEmbeddingStatusSchemas(doc, true)
	hardenPersonCardSchemas(doc, true)
	clearResponseAdditionalProperties(doc)
	hardenOperationSchemas(doc)
	applyClientCodegenExtensions(doc)
	return doc
}

func hardenOperationSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	for _, name := range []string{
		"OperationErrorResponse",
		"OperationPublicCounter",
		"OperationPublicError",
		"OperationRunSummary",
		"OperationRunDetail",
		"OperationUnavailableKind",
		"OperationRunsResponse",
		"OperationLaneStatus",
		"OperationStatusResponse",
	} {
		if schema := doc.Components.Schemas.Map()[name]; schema != nil {
			schema.AdditionalProperties = false
		}
	}
}

func baseOpenAPIDocument(includeHidden bool) *huma.OpenAPI {
	mux := http.NewServeMux()
	api := setupHumaAPI(mux, "")
	if includeHidden {
		group := huma.NewGroup(api)
		group.UseSimpleModifier(func(operation *huma.Operation) {
			operation.Hidden = false
		})
		api = group
	}
	apiV1 := setupAPIV1Group(api)
	registerHumaRoutes(api, apiV1)
	doc := api.OpenAPI()
	hardenSettingsSchemas(doc)
	hardenSavedViewSchemas(doc)
	hardenExploreSchemas(doc)
	hardenSearchCoverageSchemas(doc)
	hardenTaskLinkSchemas(doc)
	hardenPersonRelationshipSchemas(doc)
	hardenPersonSearchSchemas(doc)
	hardenActivitySchemas(doc)
	hardenMeetingSchemas(doc)
	hardenCalendarControlSchemas(doc)
	return doc
}

func hardenCalendarControlSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	request := schemas["CalendarRequest"]
	if request != nil {
		// Availability can use calendar_ids without a positional calendar_id.
		// The daemon validator still enforces the action-specific target rules.
		required := make([]string, 0, len(request.Required))
		for _, name := range request.Required {
			if name != "calendar_id" {
				required = append(required, name)
			}
		}
		request.Required = required
		if field := request.Properties["calendar_id"]; field != nil {
			field.Description = "Required for event mutations. For freebusy, use this as the target or omit it and provide calendar_ids. conflicts needs calendar_ids."
		}
		if field := request.Properties["calendar_ids"]; field != nil {
			field.Description = "Availability target IDs. When nonempty, only these calendars are checked; calendar_id may be omitted. conflicts needs at least two different calendars."
		}
		if field := request.Properties["expected_plan_fingerprint"]; field != nil {
			field.Description = "Optional precondition from a prior dry run; rejects the mutation if the OAuth account, planned writes, or normalized notification mode differs."
		}
		request.Not = &huma.Schema{
			Type: "object",
			Properties: map[string]*huma.Schema{
				"action": {Type: "string", Enum: []any{"move", "respond"}},
				"scope":  {Type: "string", Enum: []any{"future"}},
			},
			Required: []string{"action", "scope"},
		}
	}
	if attendee := schemas["GCalAttendee"]; attendee != nil {
		for name, description := range map[string]string{
			"organizer":      "Provider-controlled attendee role; do not send in event input.",
			"responseStatus": "Provider-controlled RSVP state; use the self RSVP operation to change your response.",
			"self":           "Provider-controlled marker for the authenticated attendee; do not send in event input.",
		} {
			if field := attendee.Properties[name]; field != nil {
				field.ReadOnly = true
				field.Description = description
			}
		}
	}
	input := schemas["GCalEventInput"]
	if input == nil {
		return
	}
	// The strict control decoder rejects nulls. Omission preserves a field;
	// explicit empty strings and slices clear values without a null sentinel.
	for _, field := range input.Properties {
		field.Nullable = false
	}
	for _, name := range []string{"summary", "description", "location"} {
		if field := input.Properties[name]; field != nil {
			field.Description = "Omit to preserve the existing value; use an empty string to clear it on update. JSON null is not accepted."
		}
	}
	// Plans share this event shape, but the daemon supplies these two fields.
	for name, description := range map[string]string{
		"id":               "Server-assigned event ID returned in plans. Do not send this field in a control request.",
		"attendeesOmitted": "Internal self-RSVP marker returned in plans. Do not send this field in a control request.",
	} {
		if field := input.Properties[name]; field != nil {
			field.ReadOnly = true
			field.Description = description
		}
	}
}

func hardenMeetingSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	contextRequest := schemas["MeetingContextRequest"]
	if contextRequest != nil {
		if messageIDs := contextRequest.Properties["message_ids"]; messageIDs != nil {
			messageIDs.Nullable = false
			one := 1
			messageIDs.MinItems = &one
			hardenMeetingIDItems(messageIDs)
		}
		if selection := contextRequest.Properties["selection"]; selection != nil {
			selection.Nullable = false
		}
		contextRequest.OneOf = []*huma.Schema{
			{
				Type: huma.TypeObject, Required: []string{"message_ids"},
				Properties: map[string]*huma.Schema{"message_ids": contextRequest.Properties["message_ids"]},
			},
			{
				Type: huma.TypeObject, Required: []string{"selection"},
				Properties: map[string]*huma.Schema{"selection": contextRequest.Properties["selection"]},
			},
		}
	}
	for _, name := range []string{"MeetingActionsRequest", "MeetingMetricsRequest"} {
		request := schemas[name]
		if request == nil {
			continue
		}
		for _, field := range []string{"scope", "explore"} {
			if property := request.Properties[field]; property != nil {
				property.Nullable = false
			}
		}
		request.Not = &huma.Schema{Type: huma.TypeObject, Required: []string{"scope", "explore"}}
	}
	scope := schemas["MeetingScopeRequest"]
	if scope != nil {
		if messageIDs := scope.Properties["message_ids"]; messageIDs != nil {
			messageIDs.Nullable = false
			hardenMeetingIDItems(messageIDs)
		}
		for _, field := range []string{"source_ids", "participant_ids"} {
			if property := scope.Properties[field]; property != nil {
				one := 1
				property.MinItems = &one
				hardenMeetingIDItems(property)
			}
		}
		if domains := scope.Properties["domains"]; domains != nil {
			one := 1
			domains.MinItems = &one
		}
		scope.AllOf = []*huma.Schema{
			{Not: &huma.Schema{Type: huma.TypeObject, Required: []string{"person_id", "participant_id"}}},
			{Not: &huma.Schema{Type: huma.TypeObject, Required: []string{"person_id", "participant_ids"}}},
			{Not: &huma.Schema{Type: huma.TypeObject, Required: []string{"participant_id", "participant_ids"}}},
		}
	}
}

func hardenMeetingIDItems(array *huma.Schema) {
	if array == nil || array.Items == nil {
		return
	}
	minimum, maximum := float64(1), float64(maxPublicMeetingID)
	array.Items.Minimum = &minimum
	array.Items.Maximum = &maximum
}

func hardenPersonSearchSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	response := doc.Components.Schemas.Map()["PersonSearchResponse"]
	if response != nil && response.Properties["results"] != nil {
		response.Properties["results"].Nullable = false
	}
}

func hardenPersonRelationshipSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	minProperties := 1
	for _, name := range []string{"PatchPersonRelationshipRequest", "PatchRelationshipTypeRequest"} {
		patch := doc.Components.Schemas.Map()[name]
		if patch != nil {
			patch.MinProperties = &minProperties
		}
	}
}

func hardenActivitySchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	for schemaName, arrayFields := range map[string][]string{
		"PersonDaysPage":           {"days"},
		"PersonDayPage":            {"activity", "entries"},
		"DayPage":                  {"persons", "entries"},
		"DayPerson":                {"activity"},
		"DailyNoteEntriesResponse": {"entries"},
	} {
		schema := doc.Components.Schemas.Map()[schemaName]
		if schema == nil {
			continue
		}
		for _, field := range arrayFields {
			if property := schema.Properties[field]; property != nil {
				property.Nullable = false
			}
		}
	}
	if request := doc.Components.Schemas.Map()["CreateDailyNoteEntryRequest"]; request != nil {
		if personIDs := request.Properties["person_ids"]; personIDs != nil &&
			personIDs.Items != nil {
			minimum := float64(1)
			personIDs.Items.Minimum = &minimum
		}
	}
}

func hardenTaskLinkSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	if lookup := doc.Components.Schemas.Map()["TaskLinkLookupResponse"]; lookup != nil {
		if tasks := lookup.Properties["tasks"]; tasks != nil {
			tasks.Nullable = false
		}
	}
}

func hardenSourceStatusPublicSchemas(doc *huma.OpenAPI) {
	nullablePublicObjectRefs(doc, "SourceStatus", "active_sync", "latest_sync", "last_successful_sync")
}

// nullablePublicObjectRefs publishes nullable object references as a oneOf
// with null, which Huma does not infer from pointer fields.
func nullablePublicObjectRefs(doc *huma.OpenAPI, schemaName string, names ...string) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schema := doc.Components.Schemas.Map()[schemaName]
	if schema == nil {
		return
	}
	for _, name := range names {
		if property := schema.Properties[name]; property != nil && property.Ref != "" {
			ref := property.Ref
			property.Ref = ""
			property.Type = ""
			property.Nullable = false
			property.OneOf = []*huma.Schema{{Ref: ref}, {Type: "null"}}
		}
	}
}

func hardenSourceStatusClientSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schema := doc.Components.Schemas.Map()["SourceStatus"]
	if schema == nil {
		return
	}
	nullableRuns := map[string]struct{}{
		"active_sync": {}, "latest_sync": {}, "last_successful_sync": {},
	}
	required := schema.Required[:0]
	for _, name := range schema.Required {
		if _, nullable := nullableRuns[name]; !nullable {
			required = append(required, name)
		}
	}
	schema.Required = required
	for name := range nullableRuns {
		if property := schema.Properties[name]; property != nil {
			property.Nullable = true
		}
	}
}

// embeddingStatusNullableFields are always-present nullable fields. The
// public document marks object references with nullablePublicObjectRefs; the
// Go client uses optional pointers for all of them, as with SourceStatus.
var embeddingStatusNullableFields = map[string][]string{
	"EmbeddingStatus":         {"active_generation", "diagnostics", "messages_per_minute", "eta_seconds"},
	"EmbeddingDiagnostics":    {"current_batch", "last_error", "finished_at", "last_successful_batch_at"},
	"EmbeddingBatch":          {"error"},
	"EmbeddingJobState":       {"started_at", "queued_at"},
	"EmbeddingSchedulerState": {"slot_held_since"},
}

var personCardNullableFields = map[string][]string{
	"PersonCardResult": {"card", "content", "participant_id"},
	"PersonCardCard":   {"last_interaction", "brief"},
}

func hardenPersonCardSchemas(doc *huma.OpenAPI, client bool) {
	hardenNullableObjectFields(doc, personCardNullableFields, client)
}

func hardenEmbeddingStatusSchemas(doc *huma.OpenAPI, client bool) {
	hardenNullableObjectFields(doc, embeddingStatusNullableFields, client)
}

func hardenNullableObjectFields(doc *huma.OpenAPI, fields map[string][]string, client bool) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	for schemaName, names := range fields {
		if !client {
			nullablePublicObjectRefs(doc, schemaName, names...)
			continue
		}
		schema := doc.Components.Schemas.Map()[schemaName]
		if schema == nil {
			continue
		}
		for _, name := range names {
			property := schema.Properties[name]
			if property == nil {
				continue
			}
			if property.Ref != "" {
				property.AllOf = []*huma.Schema{{Ref: property.Ref}}
				property.Ref = ""
				property.Type = "object"
			}
			property.Nullable = true
			schema.Required = slices.DeleteFunc(schema.Required, func(required string) bool { return required == name })
			nullableSchemaProperty(schema, name)
		}
	}
}

func hardenSearchCoverageSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schema := doc.Components.Schemas.Map()["SearchCoverageResponse"]
	if schema != nil && schema.Properties["actions"] != nil {
		schema.Properties["actions"].Nullable = false
		schema.Properties["actions"].Items.Enum = []any{"retry", "build_index"}
	}
}

func hardenExploreSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	dimension := &huma.Schema{
		Type: huma.TypeString,
		Enum: exploreGroupingEnum(),
	}
	schemas["ExploreGroupDimension"] = dimension
	for _, schemaName := range []string{"ExploreGroupsHTTPRequest", "FileGroupsHTTPRequest", "ExploreHTTPRequest"} {
		if schema := schemas[schemaName]; schema != nil && schema.Properties["grouping"] != nil {
			schema.Properties["grouping"].Items = &huma.Schema{Ref: "#/components/schemas/ExploreGroupDimension"}
		}
	}
	for _, schemaName := range []string{"ExploreGroupsHTTPRequest", "FileGroupsHTTPRequest"} {
		if groups := schemas[schemaName]; groups != nil && groups.Properties["grouping"] != nil {
			one := 1
			groups.Properties["grouping"].MinItems = &one
			groups.Properties["grouping"].MaxItems = &one
		}
	}
	for schemaName, properties := range map[string][]string{
		"EntryRow":                   {"matched_sender_identities", "matched_recipient_identities"},
		"ExploreFilter":              {"values"},
		"ExploreHTTPResponse":        {"rows"},
		"ExploreGroupsHTTPRequest":   {"grouping"},
		"ExploreGroupsHTTPResponse":  {"rows"},
		"FileGroupsHTTPRequest":      {"grouping", "predicate"},
		"FileGroupsHTTPResponse":     {"rows"},
		"ExploreMatchCountsRequest":  {"predicate", "row_keys"},
		"ExploreFilesHTTPResponse":   {"files"},
		"ExploreFilesHTTPRequest":    {"predicate"},
		"ExploreMatchCountsResponse": {"counts"},
		"ExplorePreflightRequest":    {"selection"},
		"ExplorePreflightResponse":   {"unavailable_actions", "action_targets"},
		"ExploreSelection":           {"predicate", "cache_revision"},
	} {
		schema := schemas[schemaName]
		if schema == nil {
			continue
		}
		for _, property := range properties {
			if schema.Properties[property] != nil {
				schema.Properties[property].Nullable = false
			}
		}
	}
}

func exploreGroupingEnum() []any {
	dimensions := explorecatalog.RequestGroupingDimensions()
	values := make([]any, len(dimensions))
	for index, dimension := range dimensions {
		values[index] = dimension
	}
	return values
}

func hardenSavedViewSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	if filter := schemas["SavedViewFilter"]; filter != nil {
		filter.Properties["values"].Nullable = false
		filter.Properties["field"].Enum = enumValues(store.SavedViewFilterFields())
		filter.Properties["operator"].Enum = enumValues(store.SavedViewFilterOperators)
	}
	if sort := schemas["SavedViewSort"]; sort != nil {
		sort.Properties["field"].Enum = enumValues([]string{explorecatalog.EntrySortField})
		sort.Properties["direction"].Enum = enumValues(explorecatalog.EntrySortDirections())
	}
	if state := schemas["SavedViewStateEnvelope"]; state != nil {
		for _, name := range []string{"filters", "grouping", "sort", "columns"} {
			state.Properties[name].Nullable = false
		}
		state.Properties["search_mode"].Enum = enumValues(explorecatalog.SearchModes())
		state.Properties["presentation"].Enum = enumValues(explorecatalog.Presentations())
		state.Properties["grouping"].Items.Enum = enumValues(explorecatalog.GroupingDimensions())
		state.Properties["columns"].Items.Enum = enumValues(store.SavedViewColumns)
	}
}

// qualifiedEnumNames derives Go constant names for enum values so a new enum
// never claims a bare name (Files, Desc) that generated clients already use.
func qualifiedEnumNames(prefix string, values []string) []any {
	names := make([]any, len(values))
	for i, value := range values {
		var name strings.Builder
		name.WriteString(prefix)
		for part := range strings.SplitSeq(value, "_") {
			if part == "id" {
				name.WriteString("ID")
				continue
			}
			name.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
		names[i] = name.String()
	}
	return names
}

func enumValues(values []string) []any {
	enum := make([]any, len(values))
	for i, value := range values {
		enum[i] = value
	}
	return enum
}

func hardenSettingsSchemas(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	value := schemas["SettingValue"]
	if value != nil {
		value.Type = ""
		value.Properties = nil
		value.Required = nil
		value.AdditionalProperties = nil
		value.OneOf = []*huma.Schema{
			settingsValueArm("string", &huma.Schema{Type: huma.TypeString}),
			settingsValueArm("integer", &huma.Schema{Type: huma.TypeInteger, Format: formatInt64}),
			settingsValueArm("number", &huma.Schema{Type: huma.TypeNumber, Format: "double"}),
			settingsValueArm("boolean", &huma.Schema{Type: huma.TypeBoolean}),
			settingsValueArm("strings", &huma.Schema{
				Type:  huma.TypeArray,
				Items: &huma.Schema{Type: huma.TypeString},
			}),
		}
	}
	if setting := schemas["Setting"]; setting != nil {
		// The enum keeps group IDs that older daemons in the compatibility
		// range still emit, so a newer generated client can validate their
		// responses. The daemon itself emits only settingsGroups.
		groupIDs := make([]any, 0, len(settingsGroups)+len(legacySettingsGroupIDs))
		for _, group := range settingsGroups {
			groupIDs = append(groupIDs, group.ID)
		}
		for _, id := range legacySettingsGroupIDs {
			groupIDs = append(groupIDs, id)
		}
		setting.Properties["group"].Enum = groupIDs
		setting.Properties["kind"].Enum = []any{"string", "integer", "number", "boolean", "string_array", "secret"}
	}
	if request := schemas["SettingsPatchRequest"]; request != nil {
		request.Properties["updates"].Nullable = false
	}
	if response := schemas["SettingsResponse"]; response != nil {
		response.Properties["settings"].Nullable = false
		response.Properties["groups"].Nullable = false
	}
}

func settingsValueArm(name string, property *huma.Schema) *huma.Schema {
	return &huma.Schema{
		Type:                 huma.TypeObject,
		AdditionalProperties: false,
		Properties:           map[string]*huma.Schema{name: property},
		Required:             []string{name},
	}
}

// OpenAPIYAML renders the OpenAPI 3.1 schema as YAML.
func OpenAPIYAML() ([]byte, error) {
	return OpenAPIYAMLVersion("3.1")
}

// OpenAPIYAMLVersion renders the schema as YAML for a supported OpenAPI
// version. Version 3.0 exists for generators that do not yet consume OpenAPI
// 3.1's JSON Schema dialect.
func OpenAPIYAMLVersion(version string) ([]byte, error) {
	switch version {
	case "3.1":
		out, err := OpenAPIDocument().YAML()
		if err != nil {
			return nil, fmt.Errorf("render OpenAPI 3.1 YAML: %w", err)
		}
		return out, nil
	case "3.0":
		out, err := openAPIClientDocument().DowngradeYAML()
		if err != nil {
			return nil, fmt.Errorf("render OpenAPI 3.0 YAML: %w", err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported openapi version %q", version)
	}
}

// OpenAPIJSONVersion renders the schema as pretty JSON.
func OpenAPIJSONVersion(version string) ([]byte, error) {
	var (
		raw []byte
		err error
	)
	switch version {
	case "3.1":
		raw, err = OpenAPIDocument().MarshalJSON()
	case "3.0":
		raw, err = openAPIClientDocument().Downgrade()
	default:
		return nil, fmt.Errorf("unsupported openapi version %q", version)
	}
	if err != nil {
		return nil, fmt.Errorf("render OpenAPI %s JSON: %w", version, err)
	}
	pretty := jsontext.Value(raw)
	if err := pretty.Indent(jsontext.WithIndent("  ")); err != nil {
		return nil, err
	}
	return append(pretty, '\n'), nil
}

func relaxResponseAdditionalProperties(doc *huma.OpenAPI) {
	replaceStrictResponseAdditionalProperties(doc, true)
}

func clearResponseAdditionalProperties(doc *huma.OpenAPI) {
	replaceStrictResponseAdditionalProperties(doc, nil)
}

func applyClientCodegenExtensions(doc *huma.OpenAPI) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	schemas := doc.Components.Schemas.Map()
	// These response properties stay required in JSON, but allow empty strings.
	for _, field := range []struct{ schema, property string }{
		{"Attendee", "email"},
		{"Attendee", "display_name"},
		{"CalendarOccurrence", "start_date"},
		{"CalendarOccurrence", "end_date"},
		{"CalendarOccurrence", "subject"},
		{"ContactCandidate", "display_name"},
		{"MediaAttachmentResult", "filename"},
		{"MediaAttachmentResult", "containing_title"},
		{"MediaAttachmentResult", "excerpt"},
		{"MessageDetail", "tab_title"},
		{"MessagingRoute", "merged_into_chat_id"},
		{"MessagingRoute", "network"},
		{"MessagingRoute", "network_label"},
		{"MessagingRoute", "provider_chat_id"},
		{"PersonBriefEnrollment", "actor"},
		{"PersonMessagingRoutesPage", "alias_reason"},
		{"ParticipantAddress", "display_value"},
		{"ParticipantAddress", "service_slug"},
		{"ParticipantAddress", "service_label"},
		{"ParticipantAddress", "scope_kind"},
		{"ParticipantAddress", "scope_value"},
		{"ParticipantAddress", "participant_display_name"},
	} {
		if schema := schemas[field.schema]; schema != nil {
			if property := schema.Properties[field.property]; property != nil {
				if property.Extensions == nil {
					property.Extensions = map[string]any{}
				}
				property.Extensions["x-omitempty"] = false
				property.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
					"validate": "omitempty",
				}
			}
		}
	}
	for _, name := range []string{"FileSearchRow", "FileSuggestionRow", "PersonFileSearchRow", "PersonFileSuggestionRow"} {
		if schema := schemas[name]; schema != nil {
			if property := schema.Properties["content_available"]; property != nil {
				setCodegenGoType(property, "*bool")
				nullableSchemaProperty(schema, "content_available")
			}
		}
	}
	const emailProperty = "email"
	if calendar := schemas["CalendarProjection"]; calendar != nil {
		for name, goType := range map[string]string{"all_day": "*bool", "sequence": "*int64"} {
			if property := calendar.Properties[name]; property != nil {
				setCodegenGoType(property, goType)
			}
		}
		// Fields the stored event does not carry are present as null, including
		// zero-capable scalars. Keep every field nullable through parsing and
		// encoding.
		for _, name := range []string{statusFieldName, "sequence", "start", "end", "all_day", "time_zone", "ical_uid"} {
			nullableSchemaProperty(calendar, name)
		}
	}
	if input := schemas["GCalEventInput"]; input != nil {
		for name, goType := range map[string]string{"attendees": "*[]GCalAttendee", "recurrence": "*[]string"} {
			if field := input.Properties[name]; field != nil {
				setCodegenGoType(field, goType)
			}
		}
	}

	if contextRequest := schemas["MeetingContextRequest"]; contextRequest != nil {
		// Keep the public one-of validation, but avoid an unusable generated
		// union overlay. The concrete fields already describe both request forms.
		contextRequest.OneOf = nil
	}
	for _, schemaName := range []string{"MeetingContextRequest", "MeetingScopeRequest"} {
		if schema := schemas[schemaName]; schema != nil {
			if messageIDs := schema.Properties["message_ids"]; messageIDs != nil {
				// Optional slices otherwise collapse omission and an explicit empty
				// slice, even though the server assigns those different meanings.
				setCodegenGoType(messageIDs, "*[]int64")
				validation := "omitempty,max=100,dive,gte=1,lte=9007199254740991"
				if schemaName == "MeetingContextRequest" {
					validation = "omitempty,min=1,max=100,dive,gte=1,lte=9007199254740991"
				}
				messageIDs.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
					"validate": validation,
				}
			}
		}
	}
	if meeting := schemas["Meeting"]; meeting != nil {
		// The Go client generator treats composed object schemas as union
		// wrappers. Runtime validation and the public schema retain these
		// cross-field rules; the generated request keeps its useful struct shape.
		meeting.AllOf = nil
		for _, property := range []string{"started_at", "ended_at"} {
			if timestamp := meeting.Properties[property]; timestamp != nil {
				setCodegenGoType(timestamp, "string")
			}
		}
		if actions := meeting.Properties["action_items"]; actions != nil {
			setCodegenGoType(actions, "*[]MeetingActionItem")
			actions.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty,max=1000,dive",
			}
		}
	}
	if person := schemas["MeetingPerson"]; person != nil {
		// As with Meeting, keep the email-or-phone rule in the public schema but
		// give the Go client a plain struct instead of a union wrapper.
		person.AnyOf = nil
		if email := person.Properties[emailProperty]; email != nil {
			// Email used to be required. Keep the Go client field a plain string
			// so existing callers still compile, and omit it when empty so a
			// phone-only attendee never sends "" against format: email.
			if email.Extensions == nil {
				email.Extensions = map[string]any{}
			}
			email.Extensions["x-go-type-skip-optional-pointer"] = true
			email.Extensions["x-omitempty"] = true
			email.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "required_without=Phone",
			}
		}
	}
	if message := schemas["ImportedMessage"]; message != nil {
		// As with Meeting, the public schema keeps the title-or-body and
		// single-body rules; the Go client gets a plain struct. A string keeps
		// the caller's UTC offset, and metadata values stay arbitrary JSON.
		message.AllOf = nil
		if sentAt := message.Properties["sent_at"]; sentAt != nil {
			setCodegenGoType(sentAt, "string")
		}
		if metadata := message.Properties["metadata"]; metadata != nil {
			if values, ok := metadata.AdditionalProperties.(*huma.Schema); ok {
				setCodegenGoType(values, "any")
			}
		}
	}
	if sender := schemas["MessageImportSender"]; sender != nil {
		sender.AnyOf = nil
	}
	if ref := schemas["MessageImportReference"]; ref != nil {
		ref.AllOf = nil
	}
	if totals := schemas["DurationTotals"]; totals != nil {
		if average := totals.Properties["average_known_seconds"]; average != nil {
			setCodegenGoType(average, "*float64")
		}
		nullableSchemaProperty(totals, "average_known_seconds")
	}
	nullableSchemaProperty(schemas["Metrics"], "first_meeting_at")
	nullableSchemaProperty(schemas["Metrics"], "last_meeting_at")
	nullableSchemaProperty(schemas["FactSummary"], "latest_claim_at")
	for schemaName, property := range map[string]string{
		"MeetingPerson":       emailProperty,
		"Source":              "account_email",
		"MessageImportSource": "account_email",
	} {
		if schema := schemas[schemaName]; schema != nil {
			if email := schema.Properties[property]; email != nil {
				setCodegenGoType(email, "string")
			}
		}
	}
	queryResult := schemas["QueryResult"]
	if queryResult != nil && queryResult.Properties != nil {
		rows := queryResult.Properties["rows"]
		if rows != nil && rows.Items != nil && rows.Items.Items != nil {
			setCodegenGoType(rows.Items.Items, "any")
		}
	}

	// An account without an alias still includes the required alias property.
	if account := schemas["CliAccountResponse"]; account != nil && account.Properties["alias"] != nil {
		account.Properties["alias"].Nullable = true
	}
	for _, fields := range []struct {
		name       string
		properties []string
	}{
		{"FileSearchRow", []string{"filename", "mime_type"}},
		{"FileMetadataResponse", []string{"filename", "mime_type"}},
		{"PersonFileSearchRow", []string{"filename", "mime_type"}},
		{"MessageRecording", []string{"filename", "mime_type"}},
		{"ChatDiscoveryResult", []string{"title", "source_display_name", "source_conversation_id", "source_identifier"}},
	} {
		if schema := schemas[fields.name]; schema != nil {
			for _, property := range fields.properties {
				if schema.Properties[property] != nil {
					schema.Properties[property].Nullable = true
				}
			}
		}
	}
	if patch := schemas["PatchPersonRequest"]; patch != nil {
		if displayName := patch.Properties["display_name"]; displayName != nil {
			if displayName.Extensions == nil {
				displayName.Extensions = map[string]any{}
			}
			displayName.Extensions["x-omitempty"] = false
			displayName.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty",
			}
		}
	}
	// A changed or unavailable passage carries an empty excerpt.
	if evidence := schemas["Evidence"]; evidence != nil {
		if excerpt := evidence.Properties["excerpt"]; excerpt != nil {
			if excerpt.Extensions == nil {
				excerpt.Extensions = map[string]any{}
			}
			excerpt.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty",
			}
		}
	}
	nullableSchemaProperty(schemas["PersonTracking"], "tracked_at")
	// The brief's structure and input boundary are raw JSON documents the
	// client hands back untouched; without this the generator emits struct{}.
	if brief := schemas["PersonBrief"]; brief != nil {
		for _, propertyName := range []string{"structured", "boundary"} {
			property := brief.Properties[propertyName]
			if property == nil {
				continue
			}
			if property.Extensions == nil {
				property.Extensions = map[string]any{}
			}
			property.Extensions["x-go-type"] = "jsontext.Value"
			property.Extensions["x-go-type-import"] = map[string]any{pathKey: "encoding/json/jsontext"}
		}
		for _, propertyName := range []string{"rejected_at", "superseded_at"} {
			nullableSchemaProperty(brief, propertyName)
		}
	}
	// Creation conflicts carry either ambiguity or participant-promotion data.
	// Keep that JSON intact instead of generating an empty details struct.
	if response := schemas["PersonCreateErrorResponse"]; response != nil {
		if details := response.Properties["details"]; details != nil {
			if details.Extensions == nil {
				details.Extensions = map[string]any{}
			}
			details.Extensions["x-go-type"] = "jsontext.Value"
			details.Extensions["x-go-type-import"] = map[string]any{pathKey: "encoding/json/jsontext"}
		}
	}
	nullableSchemaProperty(schemas["PersonBriefEnrollment"], "enabled_at")
	// Read responses preserve definitions from any stored schema version.
	if view := schemas["SavedView"]; view != nil {
		state := view.Properties["canonical_state"]
		state.Extensions = map[string]any{
			"x-go-type":        "jsontext.Value",
			"x-go-type-import": map[string]any{pathKey: "encoding/json/jsontext"},
		}
	}
	if response := schemas["PersonMergeSnapshotResponse"]; response != nil {
		if snapshot := response.Properties["snapshot"]; snapshot != nil {
			if snapshot.Extensions == nil {
				snapshot.Extensions = map[string]any{}
			}
			snapshot.Extensions["x-go-type"] = "jsontext.Value"
			snapshot.Extensions["x-go-type-import"] = map[string]any{pathKey: "encoding/json/jsontext"}
		}
	}
	if manifest := schemas["Manifest"]; manifest != nil {
		if rawFilter := manifest.Properties["raw_filter"]; rawFilter != nil {
			if rawFilter.Extensions == nil {
				rawFilter.Extensions = map[string]any{}
			}
			rawFilter.Extensions["x-go-type"] = "jsontext.Value"
			rawFilter.Extensions["x-go-type-import"] = map[string]any{pathKey: "encoding/json/jsontext"}
		}
	}
	if open := schemas["TimelineOpen"]; open != nil {
		if args := open.Properties["args"]; args != nil {
			if args.Extensions == nil {
				args.Extensions = map[string]any{}
			}
			args.AdditionalProperties = true
			args.Extensions["x-go-type"] = "map[string]jsontext.Value"
			args.Extensions["x-go-type-import"] = map[string]any{pathKey: "encoding/json/jsontext"}
		}
	}
	for schemaName, properties := range map[string][]string{
		"PersonMergeDetail": {"participants", "review_candidates", "rows", "splits"},
		"PersonMergeResult": {"review_candidates"},
		"PersonSplitResult": {"ambiguous_rows"},
	} {
		if schema := schemas[schemaName]; schema != nil {
			for _, propertyName := range properties {
				if property := schema.Properties[propertyName]; property != nil {
					if property.Extensions == nil {
						property.Extensions = map[string]any{}
					}
					property.Extensions["x-omitempty"] = false
				}
			}
		}
	}
	for _, schemaName := range []string{"ExploreGroupsHTTPRequest", "FileGroupsHTTPRequest"} {
		if groups := schemas[schemaName]; groups != nil && groups.Properties["grouping"] != nil {
			grouping := groups.Properties["grouping"]
			if grouping.Extensions == nil {
				grouping.Extensions = map[string]any{}
			}
			grouping.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "required,min=1,max=1",
			}
		}
	}
	if unavailable := schemas["ExploreCacheUnavailableResponse"]; unavailable != nil {
		if recoveryAction := unavailable.Properties["recovery_action"]; recoveryAction != nil {
			if recoveryAction.Extensions == nil {
				recoveryAction.Extensions = map[string]any{}
			}
			recoveryAction.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
				"validate": "omitempty",
			}
		}
	}
	setEnumNames := func(schema *huma.Schema, enumNames []any) {
		if schema == nil {
			return
		}
		if schema.Extensions == nil {
			schema.Extensions = map[string]any{}
		}
		schema.Extensions["x-enum-names"] = enumNames
	}
	for _, name := range []string{"FileSuggestionRow", "PersonFileSuggestionRow"} {
		schema := schemas[name]
		nullableSchemaProperty(schema, "occurred_at")
		if schema == nil {
			continue
		}
		// Unknown MIME is an empty string, not a missing property.
		if mime := schema.Properties["mime_type"]; mime != nil {
			mime.Nullable = true
		}
	}
	for _, name := range []string{"FileSuggestionHTTPRequest", "PersonFileSuggestionHTTPRequest", "FileSuggestionRow", "PersonFileSuggestionRow", "CliMessageResponse", "MessageDetail", "Person", "PersonSummary"} {
		if schema := schemas[name]; schema != nil {
			for property, suffix := range map[string]string{
				"mime_families": "MimeFamilies", "mime_family": "MimeFamily",
				"directions": "Directions", "content_state": "ContentState", "filename_match": "FilenameMatch",
				"sender_class": "SenderClass", "sender_class_basis": "SenderClassBasis", "sender_relationship": "SenderRelationship",
				"sender_class_ceiling": "SenderClassCeiling", "sender_class_ceiling_basis": "SenderClassCeilingBasis",
			} {
				field := schema.Properties[property]
				if field == nil {
					continue
				}
				if field.Type == huma.TypeArray {
					field = field.Items
				}
				values := make([]string, len(field.Enum))
				for i, value := range field.Enum {
					text, ok := value.(string)
					if !ok {
						panic("client codegen enum must contain strings")
					}
					values[i] = text
				}
				setEnumNames(field, qualifiedEnumNames(name+suffix, values))
			}
		}
	}
	if recording := schemas["MessageRecording"]; recording != nil {
		setEnumNames(recording.Properties["state"], qualifiedEnumNames("MessageRecordingState",
			[]string{recordingReady, recordingProcessing, recordingMissing, recordingFailed, recordingUnsupported, recordingMediaMissing, recordingUnavailable}))
	}
	if transcript := schemas["MessageTranscript"]; transcript != nil {
		setEnumNames(transcript.Properties["origin"], qualifiedEnumNames("MessageTranscriptOrigin", []string{"supplied", "generated"}))
	}
	if result := schemas["MediaSearchResult"]; result != nil {
		setEnumNames(result.Properties["origin"], qualifiedEnumNames("MediaSearchResultOrigin", []string{"supplied", "generated"}))
	}
	if request := schemas["CalendarRequest"]; request != nil {
		for property, names := range map[string][]any{
			"response":     qualifiedEnumNames("CalendarRequestResponse", []string{"accepted", "declined", "tentative"}),
			"scope":        qualifiedEnumNames("CalendarRequestScope", []string{"single", "future", "all"}),
			"send_updates": qualifiedEnumNames("CalendarRequestSendUpdates", []string{"none", "all", "externalOnly"}),
		} {
			setEnumNames(request.Properties[property], names)
		}
	}
	for schemaName, properties := range map[string]map[string][]any{
		"CreateAttributeDefinitionRequest": {
			"cardinality": {"Single", "Multi"},
		},
		"SecretSettingState": {
			"source": {"Stored", "Environment", "None"},
		},
	} {
		schema := schemas[schemaName]
		if schema == nil {
			continue
		}
		for property, names := range properties {
			setEnumNames(schema.Properties[property], names)
		}
	}
	for _, operation := range documentOperations(doc) {
		if operation.OperationID != "listPersonRelationshipReviews" {
			continue
		}
		for _, parameter := range operation.Parameters {
			if parameter.Name == statusFieldName {
				setEnumNames(parameter.Schema, []any{"Pending", "Accepted", "Rejected"})
			}
		}
	}
	if state := schemas["SavedViewStateEnvelope"]; state != nil {
		setEnumNames(state.Properties["grouping"].Items,
			qualifiedEnumNames("SavedViewStateEnvelopeGrouping", explorecatalog.GroupingDimensions()))
		setEnumNames(state.Properties["columns"].Items,
			qualifiedEnumNames("SavedViewStateEnvelopeColumns", store.SavedViewColumns))
		setEnumNames(state.Properties["search_mode"],
			qualifiedEnumNames("SavedViewStateEnvelopeSearchMode", explorecatalog.SearchModes()))
	}
	if filter := schemas["SavedViewFilter"]; filter != nil {
		setEnumNames(filter.Properties["field"], qualifiedEnumNames("SavedViewFilterField", store.SavedViewFilterFields()))
		setEnumNames(filter.Properties["operator"], qualifiedEnumNames("SavedViewFilterOperator", store.SavedViewFilterOperators))
	}
	if sort := schemas["SavedViewSort"]; sort != nil {
		setEnumNames(sort.Properties["field"], qualifiedEnumNames("SavedViewSortField", []string{explorecatalog.EntrySortField}))
	}
	if run := schemas["RunSavedViewResponse"]; run != nil {
		setEnumNames(run.Properties["result_kind"],
			qualifiedEnumNames("RunSavedViewResponseResultKind", []string{"entries", "groups", "files"}))
	}
	setEnumNames(schemas["ExploreGroupDimension"], []any{
		"ExploreGroupDimensionSource", "ExploreGroupDimensionParticipant", "ExploreGroupDimensionDomain",
		"ExploreGroupDimensionMessageType", "ExploreGroupDimensionMailingList", "ExploreGroupDimensionKind", "ExploreGroupDimensionYear", "ExploreGroupDimensionMonth", "ExploreGroupDimensionDay",
	})
	if counter := schemas["OperationPublicCounter"]; counter != nil {
		setEnumNames(counter.Properties["unit"], []any{
			"OperationPublicCounterUnitAttachments",
			"OperationPublicCounterUnitBooks",
			"OperationPublicCounterUnitContacts",
			"OperationPublicCounterUnitMessages",
			"OperationPublicCounterUnitPeople",
			"OperationPublicCounterUnitWrites",
		})
	}
	if response := schemas["MeetingImportResponse"]; response != nil {
		setEnumNames(response.Properties["status"], []any{
			"MeetingImportResponseStatusCreated",
			"MeetingImportResponseStatusUpdated",
		})
	}
	if response := schemas["MessageImportResponse"]; response != nil {
		setEnumNames(response.Properties["status"], []any{
			"MessageImportResponseStatusCreated",
			"MessageImportResponseStatusUpdated",
		})
	}
	if request := schemas["MeetingActionsRequest"]; request != nil {
		setEnumNames(request.Properties["status"], []any{
			"MeetingActionsRequestStatusPending",
			"MeetingActionsRequestStatusCompleted",
			"MeetingActionsRequestStatusCancelled",
			"MeetingActionsRequestStatusUnknown",
		})
	}
	// New provider enums must not claim the Muesli client's existing bare constants.
	if request := schemas["HexRemoteRequest"]; request != nil {
		setEnumNames(request.Properties["action"], qualifiedEnumNames("HexRemoteRequestAction", []string{"register", "upsert", "refresh"}))
	}
	if result := schemas["HexRemoteResult"]; result != nil {
		setEnumNames(result.Properties["status"], qualifiedEnumNames("HexRemoteResultStatus", []string{"registered", "created", "updated", "unchanged", "refreshed"}))
	}
	for _, operation := range documentOperations(doc) {
		if operation.OperationID == "importHexRecording" {
			for _, parameter := range operation.Parameters {
				if parameter.Name == "track" {
					setEnumNames(parameter.Schema, qualifiedEnumNames("ImportHexRecordingQueryTrack", []string{"system", "microphone"}))
				}
			}
		}
	}

	for schemaName, properties := range map[string]map[string][]any{
		"AppendPersonNoteRequest": {
			exploreFilterSource: {
				"AppendPersonNoteRequestSourceUser",
				"AppendPersonNoteRequestSourceCarddavImport",
				"AppendPersonNoteRequestSourceVcardImport",
				"AppendPersonNoteRequestSourceArchiveObservation",
				"AppendPersonNoteRequestSourceExtraction",
				"AppendPersonNoteRequestSourceEnrichment",
				"AppendPersonNoteRequestSourceSystem",
			},
		},
		"CreateCommunicationServiceRequest": {
			"normalization": {
				"CreateCommunicationServiceRequestNormalizationNone",
				"CreateCommunicationServiceRequestNormalizationLower",
				"CreateCommunicationServiceRequestNormalizationEmail",
				"CreateCommunicationServiceRequestNormalizationPhoneE164",
				"CreateCommunicationServiceRequestNormalizationStripAtLower",
				"CreateCommunicationServiceRequestNormalizationByAddressKind",
			},
			"scope_policy": {
				"CreateCommunicationServiceRequestScopePolicyNone",
				"CreateCommunicationServiceRequestScopePolicyOptional",
				"CreateCommunicationServiceRequestScopePolicyRequired",
			},
		},
		"CardDAVBookResponse": {
			"publish_policy": {"CardDAVBookResponsePublishPolicyManual", "CardDAVBookResponsePublishPolicyAll"},
		},
		"CardDAVBookRolesRequest": {
			"publish_policy": {"CardDAVBookRolesRequestPublishPolicyManual", "CardDAVBookRolesRequestPublishPolicyAll"},
		},
		"CardDAVConflictDetailResponse": {
			"resolution": {"CardDAVConflictDetailResponseResolutionKeepLocal", "CardDAVConflictDetailResponseResolutionKeepRemote"},
			"status":     {"CardDAVConflictDetailResponseStatusUnresolved", "CardDAVConflictDetailResponseStatusResolved"},
		},
		"CardDAVConflictResolutionResponse": {
			"resolution": {"CardDAVConflictResolutionResponseResolutionKeepLocal", "CardDAVConflictResolutionResponseResolutionKeepRemote"},
			"status":     {"CardDAVConflictResolutionResponseStatusResolved"},
		},
		"CardDAVConflictResponse": {
			"local_state":  {"CardDAVConflictResponseLocalStatePresent", "CardDAVConflictResponseLocalStateDeleted", "CardDAVConflictResponseLocalStateUnavailable"},
			"remote_state": {"CardDAVConflictResponseRemoteStatePresent", "CardDAVConflictResponseRemoteStateDeleted", "CardDAVConflictResponseRemoteStateUnavailable"},
			"status":       {"CardDAVConflictResponseStatusUnresolved", "CardDAVConflictResponseStatusResolved"},
		},
		"CardDAVContactSummaryResponse": {
			"state": {"CardDAVContactSummaryResponseStatePresent", "CardDAVContactSummaryResponseStateDeleted", "CardDAVContactSummaryResponseStateUnavailable"},
		},
		"CardDAVMicrosoftAuthorizationStatus": {
			"status": {"CardDAVMicrosoftAuthorizationStatusStatusPending", "CardDAVMicrosoftAuthorizationStatusStatusAuthorized", "CardDAVMicrosoftAuthorizationStatusStatusFailed"},
		},
		"CardDAVPublicationResponse": {
			"pending_operation": {"CardDAVPublicationResponsePendingOperationCreate", "CardDAVPublicationResponsePendingOperationUpdate", "CardDAVPublicationResponsePendingOperationDelete"},
			"state":             {"CardDAVPublicationResponseStateUnpublished", "CardDAVPublicationResponseStatePublished", "CardDAVPublicationResponseStatePending", "CardDAVPublicationResponseStateConflict"},
		},
		"CardDAVPublicationPreviewResponse": {
			"kind": {"CardDAVPublicationPreviewResponseKindCurrent", "CardDAVPublicationPreviewResponseKindPending", "CardDAVPublicationPreviewResponseKindConflict"},
		},
		"ExploreCacheUnavailableResponse": {
			"readiness": {"ExploreCacheUnavailableResponseReadinessAbsent", "ExploreCacheUnavailableResponseReadinessBuilding", "ExploreCacheUnavailableResponseReadinessInterrupted", "ExploreCacheUnavailableResponseReadinessStaleSchema", "ExploreCacheUnavailableResponseReadinessDrifted"},
		},
		"ExploreFilter": {
			"dimension": {"ExploreFilterDimensionSource", "ExploreFilterDimensionParticipant", "ExploreFilterDimensionDomain", "ExploreFilterDimensionMessageType", "ExploreFilterDimensionKind", "ExploreFilterDimensionMailingList", "ExploreFilterDimensionAfter", "ExploreFilterDimensionBefore", "ExploreFilterDimensionDeletion", "ExploreFilterDimensionIdentity", "ExploreFilterDimensionAccount", "ExploreFilterDimensionInboxState", "ExploreFilterDimensionReadState", "ExploreFilterDimensionConversationScope"},
		},
		"ExploreGroupRow": {"level": {"ExploreGroupRowLevelNone", "ExploreGroupRowLevelFirstQuartile", "ExploreGroupRowLevelSecondQuartile", "ExploreGroupRowLevelThirdQuartile", "ExploreGroupRowLevelFourthQuartile"}},
		"ExploreGroupSort": {
			"direction": {"ExploreGroupSortDirectionAsc", "ExploreGroupSortDirectionDesc"},
			"field":     {"ExploreGroupSortFieldKey", "ExploreGroupSortFieldCount", "ExploreGroupSortFieldEstimatedBytes", "ExploreGroupSortFieldLatestAt"},
		},
		"ExploreGroupsHTTPRequest": {
			"presentation": {"ExploreGroupsHTTPRequestPresentationTable"},
			"search_mode":  {"ExploreGroupsHTTPRequestSearchModeFullText", "ExploreGroupsHTTPRequestSearchModeSemantic", "ExploreGroupsHTTPRequestSearchModeHybrid"},
		},
		"ExploreHTTPRequest": {
			"presentation": {"ExploreHTTPRequestPresentationTable", "ExploreHTTPRequestPresentationTimeline", "ExploreHTTPRequestPresentationFiles", "ExploreHTTPRequestPresentationConversations"},
			"search_mode":  {"ExploreHTTPRequestSearchModeFullText", "ExploreHTTPRequestSearchModeSemantic", "ExploreHTTPRequestSearchModeHybrid"},
		},
		"IdentitySearchSort": {
			"direction": {"IdentitySearchSortDirectionAsc", "IdentitySearchSortDirectionDesc"},
			"field":     {"IdentitySearchSortFieldActivityCount", "IdentitySearchSortFieldLatestAt", "IdentitySearchSortFieldDisplayLabel"},
		},
		"ImportJobResponse": {
			"status": {
				"ImportJobResponseStatusPending",
				"ImportJobResponseStatusRunning",
				"ImportJobResponseStatusDone",
				"ImportJobResponseStatusFailed",
			},
		},
		"ExploreSelection": {"mode": {"ExploreSelectionModeExplicit", "ExploreSelectionModeAllMatching"}},
		"ExploreSort": {
			"direction": {"ExploreSortDirectionDesc", "ExploreSortDirectionAsc"},
			"field":     {"ExploreSortFieldOccurredAt"},
		},
	} {
		schema := schemas[schemaName]
		if schema == nil {
			continue
		}
		for propertyName, enumNames := range properties {
			setEnumNames(schema.Properties[propertyName], enumNames)
		}
	}
	for _, schemaName := range []string{"CardDAVConflictDetailResponse", "CardDAVConflictResponse"} {
		schema := schemas[schemaName]
		if schema == nil || schema.Properties["allowed_resolutions"] == nil {
			continue
		}
		setEnumNames(schema.Properties["allowed_resolutions"].Items, []any{
			schemaName + "AllowedResolutionsKeepLocal",
			schemaName + "AllowedResolutionsKeepRemote",
		})
	}
	// Without the override, empty-schema map values generate struct{}, which cannot carry surface="web".
	if telemetry := schemas["TelemetryEventRequest"]; telemetry != nil && telemetry.Properties["properties"] != nil {
		if values, ok := telemetry.Properties["properties"].AdditionalProperties.(*huma.Schema); ok {
			setCodegenGoType(values, "any")
		}
	}
	meeting := schemas["Meeting"]
	if meeting == nil || meeting.Properties == nil {
		return
	}
	metadata := meeting.Properties["metadata"]
	if metadata == nil {
		return
	}
	values, ok := metadata.AdditionalProperties.(*huma.Schema)
	if !ok {
		return
	}
	setCodegenGoType(values, "any")
}

func setCodegenGoType(schema *huma.Schema, goType string) {
	if schema.Extensions == nil {
		schema.Extensions = map[string]any{}
	}
	schema.Extensions["x-go-type"] = goType
}

func replaceStrictResponseAdditionalProperties(doc *huma.OpenAPI, replacement any) {
	if doc == nil || doc.Components == nil || doc.Components.Schemas == nil {
		return
	}
	reg := doc.Components.Schemas
	ops := documentOperations(doc)
	requestStrict := requestReachableSchemas(ops, reg)
	var roots []*huma.Schema
	for _, op := range ops {
		for _, resp := range op.Responses {
			for _, media := range resp.Content {
				roots = append(roots, media.Schema)
			}
		}
	}
	humaschema.Walk(reg, roots, func(schema *huma.Schema) {
		if _, ok := requestStrict[schema]; ok {
			return
		}
		if additionalProperties, ok := schema.AdditionalProperties.(bool); ok && !additionalProperties {
			schema.AdditionalProperties = replacement
		}
	})
}

func requestReachableSchemas(ops []*huma.Operation, reg huma.Registry) map[*huma.Schema]struct{} {
	var roots []*huma.Schema
	for _, op := range ops {
		if op.RequestBody == nil {
			continue
		}
		for _, media := range op.RequestBody.Content {
			roots = append(roots, media.Schema)
		}
	}
	strict := map[*huma.Schema]struct{}{}
	humaschema.Walk(reg, roots, func(schema *huma.Schema) {
		strict[schema] = struct{}{}
	})
	return strict
}

func documentOperations(doc *huma.OpenAPI) []*huma.Operation {
	if doc == nil {
		return nil
	}
	ops := []*huma.Operation{}
	for _, path := range doc.Paths {
		if path == nil {
			continue
		}
		for _, op := range []*huma.Operation{
			path.Get, path.Put, path.Post, path.Delete,
			path.Options, path.Head, path.Patch, path.Trace,
		} {
			if op != nil {
				ops = append(ops, op)
			}
		}
	}
	return ops
}

// nullableSchemaProperty keeps an always-present nullable property present in
// the generated Go client: no omitempty, and validated as optional rather than
// required, so a null timestamp round-trips instead of disappearing.
func nullableSchemaProperty(schema *huma.Schema, propertyName string) {
	if schema == nil {
		return
	}
	property := schema.Properties[propertyName]
	if property == nil {
		return
	}
	if property.Extensions == nil {
		property.Extensions = map[string]any{}
	}
	property.Extensions["x-omitempty"] = false
	property.Extensions["x-oapi-codegen-extra-tags"] = map[string]any{
		"validate": "omitempty",
	}
}

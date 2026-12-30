package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
)

// Synthetic daemon records shared by the responses below.
const (
	resultTimes        = `"created_at":"2026-07-30T12:00:00Z","updated_at":"2026-07-30T12:00:00Z"`
	resultOrganization = `{"id":4,"name":"Example Org","kind":"company","primary_domain":"example.com","description":"Synthetic description.","revision":3,` + resultTimes + `}`
	resultSuperseded   = `"envelope":{"id":1,"ordinal":0,"source":"user","vcard":{},` + resultTimes + `,"active_until":"2026-07-30T12:01:00Z"}`
	resultProfile      = `{"organization":` + resultOrganization + `,
		"names":[{"name":"Earlier Org","name_kind":"former","name_normalized":"earlier org","organization_id":4,` + resultSuperseded + `}],
		"identifiers":[{"identifier_kind":"lei","identifier_value":"LEI-1","normalized_value":"lei-1","organization_id":4,` + resultSuperseded + `}],
		"addresses":[{"address_kind":"postal","original_value":"1 Example Street","organization_id":4,` + resultSuperseded + `}],
		"contact_points":[{"address_kind":"email","normalization":"email","normalization_version":1,"normalized_value":"info@example.com","original_value":"info@example.com","organization_id":4,` + resultSuperseded + `}],
		"media":[{"has_data":false,"media_kind":"logo","original_value":"https://example.com/logo.png","organization_id":4,` + resultSuperseded + `}],
		"categories":[{"category":"Search","category_normalized":"search","organization_id":4,` + resultSuperseded + `}]}`
	resultOrgOldValue = `{"id":8,"organization_id":4,"definition_id":2,"definition_slug":"industry_focus","ordinal":2,"value":{"type":"text","text":"retrieval"},"source":"user","active_from":"2026-07-30T12:00:00Z","active_until":"2026-07-30T13:00:00Z","created_at":"2026-07-30T12:00:00Z"}`
	resultOrgValue    = `{"id":9,"organization_id":4,"definition_id":2,"definition_slug":"industry_focus","ordinal":0,"value":{"type":"text","text":"indexing"},"source":"user","active_from":"2026-07-30T13:00:00Z","created_at":"2026-07-30T13:00:00Z"}`

	resultDefinition = `{"id":3,"universal_id":"example-definition","object_type":"person","slug":"favorite_tea","label":"Favorite tea","value_type":"text","field_type":"text","cardinality":"single","ownership":"user","is_active":true,"is_sensitive":false,"revision":2,` + resultTimes + `}`
	resultOldValue   = `{"id":71,"person_id":7,"definition_id":3,"definition_slug":"favorite_tea","ordinal":0,"value":{"type":"text","text":"Assam"},"source":"user","active_from":"2026-08-20T12:30:00Z","active_until":"2026-08-21T12:30:00Z","created_at":"2026-08-20T12:30:00Z"}`
	resultNewValue   = `{"id":72,"person_id":7,"definition_id":3,"definition_slug":"favorite_tea","ordinal":0,"value":{"type":"text","text":"Sencha"},"source":"user","active_from":"2026-08-21T12:30:00Z","created_at":"2026-08-21T12:30:00Z"}`
	resultNotes      = `{"definition":{"id":9,"universal_id":"b72b3cf7-509f-4286-a0f0-bb039c85ff40","object_type":"person","slug":"notes","label":"Notes","value_type":"text","field_type":"textarea","cardinality":"single","ownership":"system","is_active":true,` + resultTimes + `},
		"current":[{"id":73,"person_id":7,"definition_id":9,"definition_slug":"notes","ordinal":0,"value":{"type":"text","text":"Likes tea\nand cake"},"source":"user","active_from":"2026-08-20T12:30:00Z","created_at":"2026-08-20T12:30:00Z"}]}`

	resultEmployment = `{"id":9,"person_id":7,"organization_id":4,"title":"Engineer","role":"Staff","start_date":{"year":2019,"month":4},"is_current":true,"is_primary":true,"source":"user","revision":3,` + resultTimes + `}`

	resultRelationshipType = `{"id":5,"slug":"mentor","forward_label":"mentor","reverse_label":"mentee","is_symmetric":false,"ownership":"user","universal_id":"example-type","revision":2,` + resultTimes + `}`
	resultRelationship     = `{"id":6,"source_person_id":7,"target_person_id":8,"relationship_type_id":5,"type_slug":"mentor","forward_label":"mentor","reverse_label":"mentee","is_symmetric":false,"start_date":{"year":2020},"status":"active","source":"user","created_by":"cli","updated_by":"cli","revision":2,"vcard_identity":{},` + resultTimes + `}`

	resultPersonMerge = `{"id":11,"survivor_person_id":7,"absorbed_person_id":8,"current_person_id":7,"survivor_vcard_uid":"uid-7","absorbed_vcard_uid":"uid-8","survivor_revision_before":3,"survivor_revision_after":4,"absorbed_revision_before":2,"actor":"cli","snapshot_sha256":"digest","snapshot_version":1,"created_at":"2026-07-30T12:00:00Z"}`
	resultCandidate   = `{"id":12,"merge_id":11,"person_id":7,"definition_id":3,"field_label":"Favorite tea","survivor_value":"Sencha","survivor_value_id":72,"absorbed_value":"Assam","absorbed_value_id":71,"state":"pending","created_at":"2026-07-30T12:00:00Z"}`
	resultPerson7     = `{"id":7,"display_name":"Alex Example","vcard_uid":"uid-7","participant_ids":[1],"revision":4,` + resultTimes + `}`
	resultPerson8     = `{"id":8,"display_name":"Blair Example","vcard_uid":"uid-8","participant_ids":[2],"revision":1,` + resultTimes + `}`

	resultAgendaItem = `{"uid":"01TASK","ref":"task-1","qualified_ref":"example#task-1","project":"example","title":"Ask about tea","revision":"1","list":"agenda","status":"open","state":"open","priority":2}`

	resultBrief = `{
  "version": 2, "status": "rejected", "generated_at": "2026-08-29T18:42:10Z",
  "rendered_text": "You talked about tea.", "sentences": [], "structured": {},
  "evidence": [{"ordinal": 0, "evidence_id": 11, "evidence_key": "key-1", "source_ref": "message:1", "source_url": "", "directness": "direct-other", "event_time": "2026-08-29T17:00:00Z", "evidence_supported": false}],
  "boundary": {}, "dropped_item_count": 1, "program_id": "example", "program_version": "v1", "renderer_policy": "v1",
  "provider": "example", "model": "example", "rejected_at": "2026-08-30T12:00:00Z", "rejected_reason": "Too short", "superseded_at": null
}`

	resultMatch = `{"id":21,"state":"candidate","basis":"exact_email","left_kind":"participant","left_id":1,"right_kind":"participant","right_id":2,"evidence":[{"evidence_kind":"email","source":"archive","detail":"alex@example.com","source_support":[]}],"review_token":"token-21","blocker":"shared_address","actionable":true,"application_pending":false,"source":"archive",` + resultTimes + `}`

	resultToken      = `{"id":"token-1","label":"Example","permissions":["search.read"],"sources":[{"id":34,"identifier":"alex@example.com","type":"gmail","sender_keys":["alex@example.com"]}],"created_at":"2026-07-30T12:00:00Z","expires_at":"2026-07-31T12:00:00Z"}`
	resultCollection = `{"id":1,"name":"Family","description":"Synthetic accounts","message_count":1234,"source_deleted_count":2,"source_ids":[34],"sources":[{"id":34,"identifier":"alex@example.com","display_name":"Alex"}],"created_at":"2026-07-30T12:00:00Z"}`
	resultAggregate  = `{"view_type":"senders","rows":[{"key":"alex@example.com","count":3,"total_size":2048,"attachment_size":1024,"attachment_count":1,"total_unique":60}]}`
	resultKataIssue  = `{"uid":"01TASK","ref":"task-1","qualified_ref":"example#task-1","project":"example","title":"Ask about tea","revision":"1","status":"open"}`

	resultRevision     = `sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`
	resultFactTarget   = `{"kind":"attribute","key":"favorite_tea","revision":"` + resultRevision + `"}`
	resultPolicy       = `{"person_uid":"uid-7","endpoint":"alex@example.com","revision":4,"stored_policy":"send_allowed","effective_policy":"draft_only","inheritance_source":"contact_method","reason":"binding_changed"}`
	resultConsent      = `{"disclosure_fingerprint":"fixture-fingerprint","consent_active":true,"changed":true}`
	resultSourcePolicy = `{"before":{"source_id":42,"revision":2,"effective_policy":"send_allowed","inheritance_source":"source","reason":"explicit_source_default"},"after":{"source_id":42,"revision":3,"effective_policy":"draft_only","inheritance_source":"system_default","reason":"draft_required"}}`
)

const resultNewDefinition = `{"object_type":"person","slug":"favorite_tea","label":"Favorite tea","value_type":"text","field_type":"text","cardinality":"single"}`

type resultReply struct {
	status int
	body   string
}

func resultReplies() map[string]resultReply {
	ok := func(body string) resultReply { return resultReply{http.StatusOK, body} }
	created := func(body string) resultReply { return resultReply{http.StatusCreated, body} }
	return map[string]resultReply{
		"GET /organizations":                                ok(`{"organizations":[` + resultOrganization + `],"total":1,"limit":25,"offset":0}`),
		"POST /organizations":                               created(resultOrganization),
		"GET /organizations/4":                              ok(resultProfile),
		"GET /organizations/5":                              ok(resultProfile),
		"PATCH /organizations/4":                            ok(resultOrganization),
		"GET /organizations/4/history":                      ok(resultProfile),
		"POST /organizations/4/merge":                       ok(resultOrganization),
		"GET /organizations/4/attributes":                   ok(`{"values":[` + resultOrgOldValue + `,` + resultOrgValue + `]}`),
		"POST /organizations/4/attributes":                  created(`{"dry_run":false,"superseded":` + resultOrgOldValue + `,"value":` + resultOrgValue + `}`),
		"DELETE /organizations/4/attributes/industry_focus": ok(`{"dry_run":true,"superseded":` + resultOrgOldValue + `}`),
		"GET /attribute-definitions":                        ok(`{"definitions":[` + resultDefinition + `]}`),
		"POST /attribute-definitions":                       created(resultDefinition),
		"GET /attribute-definitions/3":                      ok(resultDefinition),
		"PATCH /attribute-definitions/3":                    ok(resultDefinition),
		"GET /people/7/attributes":                          ok(`{"person_id":7,"attributes":[{"definition":` + resultDefinition + `,"current":[` + resultNewValue + `],"history":[` + resultOldValue + `,` + resultNewValue + `]},` + resultNotes + `]}`),
		"PUT /people/7/attributes/favorite_tea":             ok(`{"dry_run":true,"superseded":` + resultOldValue + `,"value":` + resultNewValue + `}`),
		"DELETE /people/7/attributes/favorite_tea":          ok(`{"dry_run":false,"superseded":` + resultOldValue + `}`),
		"PUT /people/7/attributes/notes":                    ok(`{"dry_run":false,"value":` + resultNewValue + `}`),
		"POST /people/7/notes/append":                       ok(`{"dry_run":false,"value":` + resultNewValue + `}`),
		"POST /employments":                                 created(resultEmployment),
		"GET /employments/9":                                ok(resultEmployment),
		"PATCH /employments/9":                              ok(resultEmployment),
		"POST /employments/9/end":                           ok(resultEmployment),
		"POST /employments/9/primary":                       ok(resultEmployment),
		"GET /people/7/employments":                         ok(`{"employments":[` + resultEmployment + `],"projection":{"employment_id":9,"organization_id":4,"organization_name":"Example Org","title":"Engineer","role":"Staff","vcard":{"org":["Example Org","Search"]}}}`),
		"GET /organizations/4/employments":                  ok(`{"employments":[` + resultEmployment + `]}`),
		"GET /relationship-types":                           ok(`{"relationship_types":[` + resultRelationshipType + `]}`),
		"POST /relationship-types":                          created(resultRelationshipType),
		"GET /relationship-types/5":                         ok(resultRelationshipType),
		"PATCH /relationship-types/5":                       ok(resultRelationshipType),
		"GET /people/7/relationships":                       ok(`{"relationships":[{"counterpart_display_name":"Blair Example","counterpart_label":"mentee","counterpart_person_id":8,"counterpart_vcard_uid":"uid-8","direction":"forward","relationship":` + resultRelationship + `}]}`),
		"POST /person-relationships":                        created(resultRelationship),
		"GET /person-relationships/6":                       ok(resultRelationship),
		"PATCH /person-relationships/6":                     ok(resultRelationship),
		"GET /person-relationship-reviews":                  ok(`{"reviews":[{"id":13,"person_id":7,"raw_related_value":"Blair","raw_related_type":"","value_kind":"text","matched_person_id":8,"status":"pending","created_at":"2026-07-30T12:00:00Z"}]}`),
		"POST /people/7/merge":                              ok(`{"merge":` + resultPersonMerge + `,"person":` + resultPerson7 + `,"review_candidates":[` + resultCandidate + `],"identity_revision":5,"cache_state":"refreshed","carddav_publish_opt_out":true}`),
		"POST /people/7/split":                              ok(`{"split":{"id":14,"merge_id":11,"source_person_id":7,"new_person_id":8,"new_person_uid":"uid-8","source_revision_before":4,"source_revision_after":5,"exact_reversal":true,"actor":"cli","created_at":"2026-07-30T12:00:00Z"},"source_person":` + resultPerson7 + `,"new_person":` + resultPerson8 + `,"exact_reversal":true,"uid_alias_disposition":"moved","ambiguous_rows":[],"unrestored_rows":[],"identity_revision":6,"cache_state":"refreshed"}`),
		"GET /people/7/merges":                              ok(`{"limit":100,"offset":0,"merges":[{"merge":` + resultPersonMerge + `,"labels":{"absorbed_address_count":0,"addresses":[],"incomplete":false,"participant_ids":[],"profiles":[]},"participant_count":2,"pending_candidate_count":1,"row_action_counts":{},"row_count":4,"split_count":0}]}`),
		"GET /person-merges/11":                             ok(`{"merge":` + resultPersonMerge + `,"labels":{"absorbed_address_count":0,"addresses":[],"incomplete":false,"participant_ids":[],"profiles":[]},"participants":[],"rows":[],"splits":[],"review_candidates":[` + resultCandidate + `]}`),
		"GET /person-merges/11/snapshot":                    ok(`{"version":1,"sha256":"digest","snapshot":{"b":1,"a":2}}`),
		"POST /person-merge-candidates/12/decision":         ok(strings.Replace(resultCandidate, "pending", "accepted", 1)),
		"GET /people/7/agenda":                              ok(`{"project":"example","truncated":true,"items":[` + resultAgendaItem + `]}`),
		"POST /people/7/agenda":                             created(`{"item":` + resultAgendaItem + `}`),
		"POST /people/7/agenda/links":                       created(`{"item":` + resultAgendaItem + `}`),
		"PATCH /people/7/agenda/task-1":                     ok(`{"item":` + resultAgendaItem + `}`),
		"DELETE /people/7/agenda/task-1":                    ok(`{"item":` + resultAgendaItem + `}`),
		"GET /people/7/brief":                               ok(resultBrief),
		"GET /people/7/brief/versions":                      ok(`{ "has_more": false, "versions": [` + resultBrief + `] }`),
		"POST /people/7/brief/generate":                     ok(`{ "run_id": "run-1", "attempt_id": "", "brief_version": 0, "brief_failure_class": "budget" }`),
		"POST /people/7/brief/reject":                       ok(resultBrief),
		"PUT /people/7/brief-enrollment":                    ok(`{ "person_id": 7, "enrolled": true, "actor": "cli", "enabled_at": null }` + "\n"),
		"POST /people":                                      created(resultPerson7),
		"GET /people":                                       ok(`{"people":[` + resultPerson7 + `,` + resultPerson8 + `]}`),
		"GET /people/7":                                     ok(resultPerson7),
		"PATCH /people/7":                                   ok(resultPerson7),
		"GET /people/directory":                             ok(`{"people":[{"id":7,"display_name":"Alex Example","last_contact_at":"2026-08-20T12:30:00Z","cadence":{"list":"B","frequency_days":60,"due_at":"2026-10-19T12:30:00Z","status":"due","stale":false}}],"next_cursor":"cursor-2"}`),
		"GET /people/7/identities":                          ok(`{"person_id":7,"identities":[{"kind":"email","value":"alex@example.com","supported":true},{"kind":"phone","value":"+15550100","supported":false}]}`),
		"POST /people/search":                               ok(`{"results":[{"person":` + resultPerson7 + `,"score":0.75}]}`),
		"POST /people/7/files/search":                       ok(`{"cache_revision":"r1","total_count":1,"search_provenance":{},"files":[{"id":31,"message_id":32,"conversation_id":33,"source_id":34,"source_identifier":"archive","source_type":"mbox","entry_key":"entry-1","key":"key-1","filename":"menu.pdf","mime_family":"pdf","mime_type":"application/pdf","containing_title":"Tea","content_state":"available","content_available":true,"occurred_at":"2026-08-20T12:30:00Z","size_bytes":10,"person_provenance":{"participant_ids":[1],"roles":["from"],"directions":["from_person"]}}]}`),
		"POST /people/7/files/suggest":                      ok(`{"index_revision":"r1","candidate_limit_reached":true,"suggestions":[{"id":31,"message_id":32,"conversation_id":33,"source_id":34,"filename":"menu.pdf","filename_match":"substring","mime_family":"pdf","mime_type":"application/pdf","content_state":"available","content_available":true,"occurred_at":"2026-08-20T12:30:00Z","size_bytes":10,"person_provenance":{"participant_ids":[1],"roles":["from"],"directions":["from_person"]}}]}`),
		"GET /identity/match-candidates":                    ok(`{"candidates":[` + resultMatch + `],"limit":100,"offset":0}`),
		"GET /identity/match-candidates/21":                 ok(resultMatch),
		"POST /identity/match-candidates/21/review/accept":  ok(`{"candidate":` + resultMatch + `,"identity_revision":5,"cache_state":"refreshed"}`),
		"POST /identity/match-candidates/21/review/reject":  ok(`{"candidate":` + strings.Replace(resultMatch, `"state":"candidate"`, `"state":"rejected"`, 1) + `,"identity_revision":5,"cache_state":"refreshed"}`),
		"GET /cli/accounts":                                 ok(`{"accounts":[{"id":34,"email":"alex@example.com","identifier":"alex@example.com","type":"gmail","display_name":"Alex","message_count":1234,"source_deleted_count":2,"last_sync":"2026-07-30T12:00:00Z"},{"id":35,"email":"old@example.com","identifier":"old@example.com","type":"mbox","display_name":"","retired":true,"merged_into_source_id":34}]}`),
		"POST /agent-tokens":                                created(strings.TrimSuffix(resultToken, "}") + `,"secret":"synthetic-secret","daemon_url":"http://127.0.0.1:8080"}`),
		"GET /agent-tokens":                                 ok(`{"tokens":[` + resultToken + `]}`),
		"GET /calendar/events":                              ok(`{"occurrences":[{"message_id":32,"series_message_id":32,"source_id":34,"ref":"evt:32","subject":"Tea","status":"confirmed","all_day":true,"start":"2026-10-10T00:00:00Z","end":"2026-10-11T00:00:00Z","start_date":"2026-10-10","end_date":"2026-10-11","attendees":[]}],"unexpandable":[{"message_id":33,"reason":"unsupported_rule"}]}`),
		"POST /carddav/participant-bindings":                ok(`{"cards_scanned":2,"participants_bound":1,"participants_unbound":0,"conflicts":1,"conflict_details":[{"participant_id":2,"person_ids":[7,8],"reason":"shared_address"}]}`),
		"GET /conversations/search":                         ok(`{"has_more":true,"results":[{"conversation_id":33,"conversation_type":"direct_chat","message_id":32,"source_id":34,"source_type":"beeper","network":"signal","source_conversation_id":"!room:example.com","title":"Tea","matched_names":["Alex Example"],"matched_tokens":["alex"],"match_kind":"exact","evidence_truncated":true}]}`),
		"GET /cli/collections":                              ok(`{"collections":[` + resultCollection + `]}`),
		"GET /cli/collection":                               ok(`{"collection":` + resultCollection + `}`),
		"GET /aggregates":                                   ok(resultAggregate),
		"GET /integrations/docbank/attachments":             ok(`{"state":"active","upload_consent":true,"folder":"Attachments","counts":{"delivered":3,"sending":1,"remaining":2,"failed":1,"reasons":{"too_large":1}},"last_error":"synthetic error"}`),
		"GET /messages/32/family":                           ok(`{"anchor_message_id":32,"pending_linkage":true,"truncated":false,"members":[{"message_id":32,"conversation_id":33,"source_id":34,"source_type":"gmail","source_identifier":"alex@example.com","account_address":"alex@example.com","account_path":"sent","subject":"Tea","sent_at":"2026-07-30T12:00:00Z","evidence":"anchor","linkage_outcome":"complete"}]}`),
		"POST /meetings/actions":                            ok(`{"schema_version":1,"archive_uid":"archive","rows":[{"meeting":{"message_id":32,"title":"Tea","occurred_at":"2026-07-30T12:00:00Z"},"action":{"title":"Buy <tea>","assignee_email":"alex@example.com","status":"pending","origin":"provider","locator":"1"}}],"total_count":1,"next_cursor":"cursor-2","coverage":{},"scope":{}}`),
		"POST /meetings/metrics":                            ok(`{"schema_version":1,"archive_uid":"archive","totals":{"meeting_count":1,"known_duration_count":1,"unknown_duration_count":0,"total_known_seconds":1800,"average_known_seconds":1800},"duration_by_basis":[],"months":[],"scope":{}}`),
		"GET /meetings/record":                              ok(`{"links":[{"ref":"evt:32","start":"2026-07-30T12:00:00Z","end":"2026-07-30T13:00:00Z","status":"confirmed","subject":"Tea"}],"message_ids":[31],"unexpandable":[]}`),
		"GET /meetings/suggestions":                         ok(`{"suggestions":[{"ref":"evt:32","member_message_id":31,"start":"2026-07-30T12:00:00Z","title":"Tea","overlap_minutes":30,"shared_attendees":1,"title_tokens":1}],"unexpandable":[]}`),
		"GET /multimodal/status":                            ok(`{"generation":{"id":2,"state":"active"},"eligible":4,"current":3,"stale":1,"retryable":0,"journal_lag":0}`),
		"GET /cli/stats":                                    ok(`{"scope_label":"alex@example.com","scope_source_count":1,"stats":{"total_messages":12,"active_messages":10,"source_deleted_messages":2,"total_threads":4,"total_attachments":3,"total_labels":2,"total_accounts":1,"database_size_bytes":2048}}`),
		"GET /cli/identities":                               ok(`{"rows":[{"account":"alex@example.com","source_id":34,"source_type":"gmail","identifier":"alex@example.com","signals":["manual"],"confirmed_at":"2026-07-30T12:00:00Z","none":false}]}`),
		"GET /integrations/kata/issues":                     ok(`{"issues":[` + resultKataIssue + `],"truncated":true}`),
		"GET /integrations/kata/issues/task-1/context":      ok(`{"issue":` + resultKataIssue + `,"next_offset":1,"passages":[{"state":"current","before":"We talked about ","after":".","evidence":{"excerpt":"tea","reference":{"message_id":32},"display":{"containing_title":"Tea"}}}]}`),
		"POST /people/delivery-policy/read":                 ok(resultPolicy),
		"POST /people/delivery-policy/write":                ok(resultSourcePolicy),
		"GET /person-fact-targets":                          ok(`{ "targets": [{"kind":"attribute","key":"favorite_tea","revision":"r1","universal_id":"example-definition","slug":"favorite_tea","description":"Tea","value_type":"text","cardinality":"single","choices":[],"fields":[],"sensitive":false}] }`),
		"GET /people/7/fact-evidence":                       ok(`{"evidence":[{"id":9,"evidence_key":"evidence-key","source_class":"public","directness":"direct-self","authority":"authoritative","source_ref":"message:42","source_url":"","subject_person_id":7,"subject_ref":"synthetic","excerpt":"Synthetic evidence","content_sha256":"digest","source_version":"v1","event_time":"2026-08-22T10:00:00Z","recorded_time":"2026-08-22T11:00:00Z","identity_score":990,"supported":true,"created_at":"2026-08-22T12:00:00Z"}]}`),
		"GET /people/7/fact-evidence-status-events":         ok(`{"events":[{"id":4,"generation_id":6,"evidence_key":"evidence-key","source_version":"v1","supported":false,"reason":"retired","created_at":"2026-08-22T12:00:00Z"}]}`),
		"GET /people/7/fact-claims":                         ok(`{"claims":[{"id":8,"generation_id":6,"claim_key":"claim-key","kind":"fact","status":"fresh","program_id":"example","program_version":"v1","program_fingerprint":"aa","target":` + resultFactTarget + `,"relation":"support","submitted_value":"Sencha","evidence_ids":[9],"origin":"extraction","confidence":{"reported_score":900},"created_at":"2026-08-22T12:00:00Z"}]}`),
		"GET /people/7/fact-decisions":                      ok(`{"decisions":[{"id":7,"resolution_id":5,"decision_key":"decision-key","claim_key":"claim-key","action":"applied","reason":"applied-projection","score":{"total":21},"projection":{"kind":"person_attribute_value","row_id":72},"created_at":"2026-08-22T12:00:00Z"}]}`),
		"GET /people/7/fact-pins":                           ok(`{"pins":[{"target":` + resultFactTarget + `,"pinned":true,"actor":"cli","event_id":4}]}`),
		"PUT /people/7/fact-pins/attribute/favorite_tea":    ok(`{ "state": {"target":` + resultFactTarget + `,"pinned":true}, "projections": [{"kind":"person_attribute_value","row_id":72}], "resolutions": [] }`),
		"GET /identity/scoring/status":                      ok(`{"enabled":true,"model_id":"example","minimum_probability":0.8,"batch_size":10,"disclosure":{"endpoint":"https://example.com/score","model_id":"example","packet_schema":"v1","retention_declaration":"none","policy_version":"v1"},"disclosure_fingerprint":"fixture-fingerprint","credential_available":true,"consent_active":false,"ready":false,"blocker":"consent_required","data_fields":"names"}`),
		"POST /identity/scoring/run":                        ok(`{"processed":1,"results":[{"candidate_id":17,"review_token":"token-17","model_id":"example","packet_schema":"v1","policy_version":"v1","evidence_classes":["email"],"probability":0.81,"proposed_action":"needs_review","blockers":["example"],"status":"scored"}]}`),
		"POST /identity/scoring/consent":                    ok(resultConsent),
		"POST /identity/scoring/revoke":                     ok(resultConsent),
		"GET /identity/scoring/history":                     ok(`{"candidate_id":17,"limit":100,"next_before_id":3,"judgments":[{"id":3,"candidate_id":17,"blockers":[],"fingerprint":"aa","model_id":"example","outcome":"match","policy_version":"v1","question_version":"v1","probability":0.81,"status":"scored","created_at":"2026-07-30T12:00:00Z"}]}`),
	}
}

// resultCommandLines lists each command that returns one result. Both formats
// run for every line.
var resultCommandLines = [][]string{
	{"organization", "list"},
	{"organization", "create", "Example Org"},
	{"organization", "show", "4"},
	{"organization", "show", "4", "--history"},
	{"organization", "set", "4", "--name", "Example Org"},
	{"organization", "retire", "4"},
	{"organization", "unretire", "4"},
	{"organization", "merge", "4", "5"},
	{"organization", "attribute", "list", "4"},
	{"organization", "attribute", "set", "4", "--definition", "industry_focus", "--text", "indexing"},
	{"organization", "attribute", "clear", "4", "industry_focus", "--dry-run"},
	{"attribute-definition", "list"},
	{"attribute-definition", "get", "3"},
	{"attribute-definition", "create", "--definition", resultNewDefinition},
	{"attribute-definition", "rename", "3", "--label", "Favorite tea"},
	{"employment", "add", "--person", "7", "--organization", "4"},
	{"employment", "show", "9"},
	{"employment", "set", "9", "--title", "Engineer"},
	{"employment", "end", "9", "--end", "2026-06"},
	{"employment", "set-primary", "9"},
	{"employment", "list", "--person", "7"},
	{"employment", "list", "--organization", "4"},
	{"relationship-type", "list"},
	{"relationship-type", "create", "mentor", "mentor", "mentee"},
	{"relationship-type", "update", "5", "--color", "blue"},
	{"person", "relationship", "list", "7"},
	{"person", "relationship", "add", "7", "mentor", "8"},
	{"person", "relationship", "end", "6", "2026"},
	{"person", "relationship", "reviews"},
	{"person", "attributes", "list", "7"},
	{"person", "attributes", "list", "7", "--history"},
	{"person", "attributes", "set", "7", "favorite_tea", "--value", "Sencha", "--dry-run"},
	{"person", "attributes", "clear", "7", "favorite_tea"},
	{"person", "notes", "get", "7"},
	{"person", "notes", "set", "7", "--text", "Sencha"},
	{"person", "notes", "append", "7", "--text", "Sencha"},
	{"person", "merge", "7", "8", "--survivor-revision", "3", "--absorbed-revision", "2", "--idempotency-key", "key-1"},
	{"person", "split", "7", "--merge-id", "11", "--revision", "4", "--idempotency-key", "key-1"},
	{"person", "merge-history", "7"},
	{"person", "merge-show", "11"},
	{"person", "merge-show", "11", "--snapshot"},
	{"person", "merge-candidate", "12", "--person-id", "7", "--revision", "4", "--decision", "accepted"},
	{"person", "agenda", "list", "7"},
	{"person", "agenda", "create", "7", "--title", "Ask about tea", "--idempotency-key", "key-1"},
	{"person", "agenda", "link", "7", "task-1"},
	{"person", "agenda", "edit", "7", "task-1", "--list", "agenda"},
	{"person", "agenda", "unlink", "7", "task-1"},
	{"person", "brief", "show", "7"},
	{"person", "brief", "history", "7"},
	{"person", "brief", "generate", "7"},
	{"person", "brief", "reject", "7", "--reason", "Too short"},
	{"person", "brief", "enroll", "7"},
	{"person", "brief", "unenroll", "7"},
	{"person", "read-delivery-policy", "uid-7", "--endpoint", "alex@example.com"},
	{"person", "set-delivery-policy", "uid-7", "draft_only", "--expected-revision", "2", "--reason", "test"},
	{"person", "clear-delivery-policy", "uid-7", "--expected-revision", "2", "--reason", "test"},
	{"person", "facts", "catalog"},
	{"person", "facts", "evidence", "7"},
	{"person", "facts", "evidence-status", "7"},
	{"person", "facts", "claims", "7"},
	{"person", "facts", "decisions", "7"},
	{"person", "facts", "pins", "7"},
	{"person", "facts", "pin", "7", "attribute", "favorite_tea"},
	{"person", "facts", "unpin", "7", "attribute", "favorite_tea"},
	{"person", "scoring", "status"},
	{"person", "scoring", "consent", "fixture-fingerprint"},
	{"person", "scoring", "revoke", "fixture-fingerprint"},
	{"person", "scoring", "run"},
	{"person", "scoring", "history"},
	{"person", "promote", "1"},
	{"person", "list"},
	{"person", "set-display-name", "7", "Alex Example"},
	{"person", "directory"},
	{"person", "identities", "7"},
	{"person", "search", "tea"},
	{"person", "files", "7"},
	{"person", "files", "7", "--fuzzy-filename", "--filename", "menu"},
	{"identity", "matches", "list"},
	{"identity", "matches", "show", "21"},
	{"identity", "matches", "accept", "21", "--review-token", "token-21"},
	{"identity", "matches", "reject", "21", "--review-token", "token-21"},
	{"identity", "list"},
	{"identity", "show", "alex@example.com"},
	{"account", "list"},
	{"account", "list", "--include-retired"},
	{"agent-token", "issue", "--label", "Example", "--permissions", "search.read", "--source-ids", "34"},
	{"agent-token", "list"},
	{"calendar", "events", "--from", "2026-10-10", "--to", "2026-10-11"},
	{"carddav", "bind-participants", "--dry-run"},
	{"chat", "find", "alex"},
	{"collection", "list"},
	{"collection", "show", "Family"},
	{"sender", "list"},
	{"domain", "list"},
	{"label", "list"},
	{"docbank", "attachments", "status"},
	{"family", "show", "32"},
	{"kata", "issues", "--message", "32"},
	{"kata", "context", "task-1"},
	{"meetings", "actions"},
	{"meetings", "metrics"},
	{"meetings", "links", "31"},
	{"meetings", "suggest", "31"},
	{"multimodal", "status"},
	{"stats", "--account", "alex@example.com"},
}

// daemonResultCommandLines lists commands the CLI forwards. The daemon's own
// process returns the result and chooses the format, so these run there.
var daemonResultCommandLines = [][]string{
	{"person", "sweep", "status"},
	{"person", "sweep", "history"},
	{"person", "enrichment", "status"},
	{"person", "enrichment", "profiles"},
	{"person", "enrichment", "history"},
	{"person", "enrichment", "revoke", "--all"},
	{"person", "provider", "list"},
	{"person", "provider", "status", "--all"},
	{"person", "provider", "status", "--all", "--semantic-embeddings"},
	{"person", "provider", "revoke", "--all"},
	{"person", "provider", "revoke", "--all", "--semantic-embeddings"},
	{"person", "provider", "history"},
	{"credentials", "list"},
	{"deletion", "list"},
	{"diagnose", "acquisition", "--source-id", "1"},
	{"mcp", "status"},
	{"remote", "show"},
}

// resultCommandHome points the CLI at a synthetic daemon.
func resultCommandHome(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	home := t.TempDir()
	config := fmt.Sprintf("[remote]\nurl = %q\nallow_insecure = true\n", server.URL)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600))
	return home
}

func serveResultReplies(replies map[string]resultReply) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reply, ok := replies[r.Method+" "+strings.TrimPrefix(r.URL.Path, "/api/v1")]
		if !ok {
			http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	}
}

// daemonResultHome creates a synthetic archive that
// has a configured people provider.
func daemonResultHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	st, err := store.OpenForTest(t.Context(), filepath.Join(home, "msgvault.db"))
	require.NoError(t, err)
	require.NoError(t, st.InitSchema())
	_, err = st.GetOrCreateSource("gmail", "alex@example.com")
	require.NoError(t, err)
	require.NoError(t, st.Close())
	config := `[people.sweep.providers.example]
protocol = "openai_chat_completions"
endpoint = "https://example.com/v1/chat/completions"
model = "example"
`
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600))
	return home
}

func eachResultCommand(t *testing.T, lines [][]string, run func(t *testing.T, args []string, asJSON bool)) {
	t.Helper()
	for _, line := range lines {
		for _, asJSON := range []bool{false, true} {
			args := append([]string{}, line...)
			if asJSON {
				args = append(args, "--json")
			}
			t.Run(strings.Join(args, " "), func(t *testing.T) { run(t, args, asJSON) })
		}
	}
}

// The golden transcripts hold stdout and stderr for both formats of each
// command. Run with -update after an intended output change.
func TestResultCommandsRenderTextAndJSON(t *testing.T) {
	checkResultTranscript(t, resultCommandHome(t, serveResultReplies(resultReplies())),
		resultCommandLines, "result_commands.golden.txt")
}

func TestDaemonResultCommandsRenderTextAndJSON(t *testing.T) {
	checkResultTranscript(t, daemonResultHome(t), daemonResultCommandLines, "daemon_result_commands.golden.txt")
}

func executeResultCommand(t *testing.T, home string, stdout, stderr io.Writer, args []string) error {
	t.Helper()
	forwardedPerson := args[0] == "person" && (args[1] == "provider" || args[1] == "sweep" || args[1] == "enrichment")
	if args[0] != "deletion" && !forwardedPerson {
		return executeRootForTest(t.Context(), nil, stdout, stderr, append([]string{"--home", home}, args...)...)
	}

	// The daemon renders forwarded commands on the open archive.
	cfg := lifecycleTestConfig(home)
	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	a := &storeAPIAdapter{store: st, config: cfg}
	return a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
		w := stdout
		if event.Type == cliStreamStderr {
			w = stderr
		}
		_, err := io.WriteString(w, event.Data)
		return err
	})
}

func checkResultTranscript(t *testing.T, home string, lines [][]string, golden string) {
	t.Helper()
	var transcript bytes.Buffer
	eachResultCommand(t, lines, func(t *testing.T, args []string, asJSON bool) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		require.NoError(t, executeResultCommand(t, home, &stdout, &stderr, args), "%s", stderr.String())
		if asJSON {
			assert.True(t, json.Valid(stdout.Bytes()), "%s", stdout.String())
		}
		fmt.Fprintf(&transcript, "$ msgvault %s\n%s", strings.Join(args, " "), stdout.String())
		if stderr.Len() > 0 {
			fmt.Fprintf(&transcript, "[stderr]\n%s", stderr.String())
		}
	})
	path := filepath.Join("testdata", golden)
	if *updateGolden {
		require.NoError(t, os.WriteFile(path, transcript.Bytes(), 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, strings.ReplaceAll(string(want), "\r\n", "\n"), transcript.String())
}

func TestResultCommandsReportOperationErrors(t *testing.T) {
	home := resultCommandHome(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"synthetic_conflict","message":"Synthetic conflict"}`)
	})
	eachResultCommand(t, resultCommandLines, func(t *testing.T, args []string, asJSON bool) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := executeRootForTest(t.Context(), nil, &stdout, &stderr, append([]string{"--home", home}, args...)...)
		require.ErrorContains(t, err, "Synthetic conflict")
		assert.Empty(t, stdout.String())
		assert.Equal(t, asJSON, json.Valid(stderr.Bytes()), "%s", stderr.String())
	})
}

var errResultWrite = errors.New("synthetic write failure")

type failingResultWriter struct{}

func (failingResultWriter) Write([]byte) (int, error) { return 0, errResultWrite }

func TestResultCommandsReportWriteFailures(t *testing.T) {
	checkResultWriteFailures(t, resultCommandHome(t, serveResultReplies(resultReplies())), resultCommandLines)
	checkResultWriteFailures(t, resultCommandHome(t, serveResultReplies(nil)), [][]string{
		{"attribute-definition", "create", "--definition", resultNewDefinition, "--dry-run"},
	})
}

func TestDaemonResultCommandsReportWriteFailures(t *testing.T) {
	var lines [][]string
	for _, line := range daemonResultCommandLines {
		// These print nothing as text when the archive has no rows.
		if name := line[len(line)-1]; name != "profiles" && line[0] != "credentials" && (line[1] != "enrichment" || name != "history") {
			lines = append(lines, line)
		}
	}
	checkResultWriteFailures(t, daemonResultHome(t), lines)
}

func checkResultWriteFailures(t *testing.T, home string, lines [][]string) {
	t.Helper()
	eachResultCommand(t, lines, func(t *testing.T, args []string, _ bool) {
		t.Helper()
		err := executeResultCommand(t, home, failingResultWriter{}, io.Discard, args)
		require.ErrorIs(t, err, errResultWrite)
	})
}

func TestResultCommandsRejectAnEmptySuccessBody(t *testing.T) {
	home := resultCommandHome(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
	})
	eachResultCommand(t, [][]string{
		{"organization", "attribute", "set", "4", "--definition", "industry_focus", "--text", "indexing"},
		{"organization", "attribute", "clear", "4", "industry_focus"},
		{"organization", "create", "Example Org"},
	}, func(t *testing.T, args []string, _ bool) {
		t.Helper()
		var stdout bytes.Buffer
		err := executeRootForTest(t.Context(), nil, &stdout, io.Discard, append([]string{"--home", home}, args...)...)
		require.ErrorContains(t, err, "JSON response body")
		assert.Empty(t, stdout.String())
	})
}

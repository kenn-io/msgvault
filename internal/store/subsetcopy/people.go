package subsetcopy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store/personmerge"
	"go.kenn.io/msgvault/internal/vcard"
)

// Options controls optional sensitive metadata included in a subset.
type Options struct {
	IncludeIdentity       bool
	IncludeAttributes     bool
	IncludeProfiles       bool
	IncludeVCardResources bool
}

// Result holds the summary of a subset copy operation.
type Result struct {
	FTSError                  error // Nonfatal failure to index the copied messages.
	Messages                  int64
	Conversations             int64
	Participants              int64
	Labels                    int64
	Sources                   int64
	Organizations             int64
	Employments               int64
	PersonMergePackets        int64
	OmittedPersonMergePackets int64
	OmittedAttachmentFiles    int64
	DBSize                    int64
	Elapsed                   time.Duration
}

// CopyPeople copies the participants of selected messages and any linked
// identities, profiles and history allowed by the caller's export options.
// It runs inside the copy transaction after the message selection is fixed.
func CopyPeople(ctx context.Context, tx *sql.Tx, options Options, result *Result) error {
	res, err := ByName(ctx, tx, "participants", `id IN (
			SELECT sender_id FROM src.messages
			WHERE id IN (SELECT id FROM selected_messages)
			UNION
			SELECT participant_id FROM src.message_recipients
			WHERE message_id IN (SELECT id FROM selected_messages)
			UNION
			SELECT participant_id FROM src.reactions
			WHERE message_id IN (SELECT id FROM selected_messages)
		)`)
	if err != nil {
		return fmt.Errorf("copy participants: %w", err)
	}
	if result.Participants, err = res.RowsAffected(); err != nil {
		return fmt.Errorf("participants rows affected: %w", err)
	}

	// Identity policy (see CopySubset): by default the boundary stays
	// message-derived. With includeIdentity, expand the participant set
	// through the closure of link edges and shared person bindings so
	// every included identity cluster and person profile is complete —
	// components can pass through participants with no copied messages.
	if options.IncludeIdentity {
		// Reference edges follow person-valued attribute record references out
		// of the included identity set. Organization attributes reached through
		// an included person's employments contribute the same kind of edge,
		// but only on sources whose schema has those tables, and only when the
		// organizations themselves cross the boundary (IncludeProfiles) with
		// attributes opted in.
		referenceEdges := `SELECT owner_pp.participant_id, target_pp.participant_id
					FROM src.person_attribute_values value
					JOIN src.person_participants owner_pp
					  ON owner_pp.person_id = value.person_id
					JOIN src.person_participants target_pp
					  ON target_pp.person_id = value.value_record_id
					WHERE value.value_record_type = 'person'
					  AND ?`
		args := []any{options.IncludeAttributes}
		hasEmployments, err := SourceTableExists(ctx, tx, "employments")
		if err != nil {
			return fmt.Errorf("check employment schema: %w", err)
		}
		hasOrganizationValues, err := SourceTableExists(ctx, tx, "organization_attribute_values")
		if err != nil {
			return fmt.Errorf("check organization attribute schema: %w", err)
		}
		if hasEmployments && hasOrganizationValues {
			referenceEdges += `
					UNION ALL
					SELECT owner_pp.participant_id, target_pp.participant_id
					FROM src.employments employment
					JOIN src.person_participants owner_pp
					  ON owner_pp.person_id = employment.person_id
					JOIN src.organization_attribute_values value
					  ON value.organization_id = employment.organization_id
					JOIN src.person_participants target_pp
					  ON target_pp.person_id = value.value_record_id
					WHERE value.value_record_type = 'person'
					  AND ?`
			args = append(args, options.IncludeAttributes && options.IncludeProfiles)
		}
		res, err = ByName(ctx, tx, "participants", `id IN (
				WITH RECURSIVE symmetric_edge(a, b) AS (
					SELECT participant_a, participant_b FROM src.participant_links
					UNION ALL
					SELECT pp1.participant_id, pp2.participant_id
					FROM src.person_participants pp1
					JOIN src.person_participants pp2
					  ON pp2.person_id = pp1.person_id
					 AND pp2.participant_id != pp1.participant_id
				), reference_edge(a, b) AS (
					`+referenceEdges+`
				), identity(id) AS (
					SELECT id FROM participants
					UNION
					SELECT CASE WHEN symmetric_edge.a = identity.id
					            THEN symmetric_edge.b ELSE symmetric_edge.a END
					FROM symmetric_edge
					JOIN identity
					  ON identity.id IN (symmetric_edge.a, symmetric_edge.b)
					UNION
					SELECT reference_edge.b
					FROM reference_edge
					JOIN identity ON identity.id = reference_edge.a
				)
				SELECT id FROM identity
			)
			  AND id NOT IN (SELECT id FROM participants)`, args...)
		if err != nil {
			return fmt.Errorf("copy identity-closure participants: %w", err)
		}
		identityMates, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("identity-closure participants rows affected: %w", err)
		}
		result.Participants += identityMates
	}

	if err := copyParticipantLinks(ctx, tx, options.IncludeProfiles); err != nil {
		return fmt.Errorf("copy participant_links: %w", err)
	}

	// Only complete profiles are copied: a person with any binding outside
	// the subset is skipped, because a partial binding set under the
	// original revision would misrepresent the curated profile. With
	// includeIdentity, the closure above already pulled every bound
	// participant in, so no touched person is skipped.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO persons
			(id, vcard_uid, display_name, revision, created_at, updated_at)
		SELECT p.id, p.vcard_uid, p.display_name, p.revision, p.created_at, p.updated_at
		FROM src.persons p
		WHERE EXISTS (
			SELECT 1 FROM src.person_participants pp
			WHERE pp.person_id = p.id
			  AND pp.participant_id IN (SELECT id FROM participants)
		)
		  AND NOT EXISTS (
			SELECT 1 FROM src.person_participants pp
			WHERE pp.person_id = p.id
			  AND pp.participant_id NOT IN (SELECT id FROM participants)
		)`); err != nil {
		return fmt.Errorf("copy persons: %w", err)
	}

	// Without the match history a copied member could never leave with its match,
	// so it is an ordinary member there.
	matchOwned := "FALSE"
	if options.IncludeProfiles {
		has, err := SourceColumnExists(ctx, tx, "person_participants", "match_owned")
		if err != nil {
			return err
		}
		if has {
			matchOwned = "match_owned"
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO person_participants (person_id, participant_id, match_owned)
		SELECT person_id, participant_id, `+matchOwned+`
		FROM src.person_participants
		WHERE person_id IN (SELECT id FROM persons)
		  AND participant_id IN (SELECT id FROM participants)`); err != nil {
		return fmt.Errorf("copy person_participants: %w", err)
	}
	if err := reconcileSubsetCommunicationServices(ctx, tx, options.IncludeProfiles); err != nil {
		return err
	}

	if options.IncludeProfiles {
		extraSources, err := copyStructuredProfiles(ctx, tx)
		if err != nil {
			return err
		}
		result.Sources += extraSources
		if _, err := ByName(ctx, tx, "person_tracking",
			`person_id IN (SELECT id FROM persons)`); err != nil {
			return fmt.Errorf("copy person tracking: %w", err)
		}
		if options.IncludeVCardResources {
			if err := copyVCardResourceEnvelopes(ctx, tx); err != nil {
				return err
			}
		}
		if err := copySubsetRelationships(ctx, tx); err != nil {
			return err
		}
		if err := copyEmploymentData(ctx, tx, result); err != nil {
			return err
		}
	}
	if err := copyPersonDisplayNameOwners(ctx, tx); err != nil {
		return err
	}

	if options.IncludeAttributes {
		hasSensitive, err := SourceColumnExists(
			ctx,
			tx, "attribute_definitions", "is_sensitive")
		if err != nil {
			return fmt.Errorf("inspect source attribute definitions: %w", err)
		}
		sensitiveExpression := "FALSE"
		if hasSensitive {
			sensitiveExpression = "is_sensitive"
		}
		if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE provisional_attribute_definition_ids AS
			SELECT universal_id, id FROM attribute_definitions`); err != nil {
			return fmt.Errorf("remember provisional subset attribute definitions: %w", err)
		}
		// The destination is a brand-new archive and has no attribute values.
		// Remove its provisional seeds so source slugs cross the archive boundary
		// unchanged; post-copy InitSchema installs any missing seeds afterward.
		if _, err := tx.ExecContext(ctx, `DELETE FROM attribute_definitions`); err != nil {
			return fmt.Errorf("clear provisional subset attribute definitions: %w", err)
		}
		// Definitions remain portable by universal_id. When a shipped definition
		// already had the same provisional ID in both archives, retain that ID so
		// merge snapshots and immutable results stay self-consistent. Custom or
		// otherwise remapped definitions still receive destination-local IDs; a
		// merge packet that embeds one is conservatively omitted below.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO attribute_definitions (
		    id, universal_id, object_type, slug, label, description,
		    value_type, field_type, record_target, cardinality, display_order,
		    is_required, ownership, ui_creatable, ui_editable, api_mutable,
		    is_searchable, is_sensitive, is_audited, is_deletable, history_exempt,
		    derived_source, options, vcard_property, is_active, revision,
		    created_at, updated_at
		)
		SELECT
		    CASE WHEN provisional.id = source.id THEN source.id ELSE NULL END,
		    source.universal_id, source.object_type, source.slug, source.label,
		    source.description,
		    value_type, field_type, record_target, cardinality, display_order,
		    is_required, ownership, ui_creatable, ui_editable, api_mutable,
		    is_searchable, %s AS is_sensitive, is_audited, is_deletable, history_exempt,
		    derived_source, options, vcard_property, is_active, revision,
		    created_at, updated_at
		FROM src.attribute_definitions source
		LEFT JOIN provisional_attribute_definition_ids provisional
		  ON provisional.universal_id = source.universal_id
		WHERE source.object_type IN ('person', 'organization')
		ON CONFLICT(universal_id) DO UPDATE SET
		    object_type = excluded.object_type,
		    slug = excluded.slug,
		    label = excluded.label,
		    description = excluded.description,
		    value_type = excluded.value_type,
		    field_type = excluded.field_type,
		    record_target = excluded.record_target,
		    cardinality = excluded.cardinality,
		    display_order = excluded.display_order,
		    is_required = excluded.is_required,
		    ownership = excluded.ownership,
		    ui_creatable = excluded.ui_creatable,
		    ui_editable = excluded.ui_editable,
		    api_mutable = excluded.api_mutable,
		    is_searchable = excluded.is_searchable,
		    is_sensitive = excluded.is_sensitive,
		    is_audited = excluded.is_audited,
		    is_deletable = excluded.is_deletable,
		    history_exempt = excluded.history_exempt,
		    derived_source = excluded.derived_source,
		    options = excluded.options,
		    vcard_property = excluded.vcard_property,
		    is_active = excluded.is_active,
		    revision = excluded.revision,
		    created_at = excluded.created_at,
		    updated_at = excluded.updated_at`, sensitiveExpression)); err != nil {
			return fmt.Errorf("copy person attribute definitions: %w", err)
		}

		// Preserve complete value history for copied people. Record references
		// only survive when their target person crossed the selected identity
		// boundary, preventing a subset from containing a dangling private ID.
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO person_attribute_values (
		    id, person_id, definition_id, ordinal,
		    value_text, value_integer, value_real, value_boolean,
		    value_date, value_timestamp, value_json,
		    value_record_type, value_record_id,
		    active_from, active_until, created_at, superseded_at,
		    source, source_ref, confidence, actor
		)
		SELECT
		    value.id, value.person_id, destination_definition.id, value.ordinal,
		    value.value_text, value.value_integer, value.value_real,
		    value.value_boolean, value.value_date, value.value_timestamp,
		    value.value_json, value.value_record_type, value.value_record_id,
		    value.active_from, value.active_until, value.created_at,
		    value.superseded_at, value.source, value.source_ref,
		    value.confidence, value.actor
		FROM src.person_attribute_values value
		JOIN src.attribute_definitions source_definition
		  ON source_definition.id = value.definition_id
		JOIN attribute_definitions destination_definition
		  ON destination_definition.universal_id = source_definition.universal_id
		WHERE value.person_id IN (SELECT id FROM persons)
		  AND (
		    value.value_record_type IS NULL
		    OR (
		      value.value_record_type = 'person'
		      AND value.value_record_id IN (SELECT id FROM persons)
		    )
		  )`); err != nil {
			return fmt.Errorf("copy person attribute values: %w", err)
		}

		// Organization attribute values follow the same universal_id mapping and
		// record-reference boundary. The organizations themselves only cross the
		// subset boundary through employment references (IncludeProfiles), so
		// without that opt-in this copy is vacuous.
		hasOrganizationValues, err := SourceTableExists(ctx, tx, "organization_attribute_values")
		if err != nil {
			return fmt.Errorf("check organization attribute schema: %w", err)
		}
		if hasOrganizationValues {
			if _, err := tx.ExecContext(ctx, `
			INSERT INTO organization_attribute_values (
			    id, organization_id, definition_id, ordinal,
			    value_text, value_integer, value_real, value_boolean,
			    value_date, value_timestamp, value_json,
			    value_record_type, value_record_id,
			    active_from, active_until, created_at, superseded_at,
			    source, source_ref, confidence, actor
			)
			SELECT
			    value.id, value.organization_id, destination_definition.id,
			    value.ordinal, value.value_text, value.value_integer,
			    value.value_real, value.value_boolean, value.value_date,
			    value.value_timestamp, value.value_json, value.value_record_type,
			    value.value_record_id, value.active_from, value.active_until,
			    value.created_at, value.superseded_at, value.source,
			    value.source_ref, value.confidence, value.actor
			FROM src.organization_attribute_values value
			JOIN src.attribute_definitions source_definition
			  ON source_definition.id = value.definition_id
			JOIN attribute_definitions destination_definition
			  ON destination_definition.universal_id = source_definition.universal_id
			WHERE value.organization_id IN (SELECT id FROM organizations)
			  AND (
			    value.value_record_type IS NULL
			    OR (
			      value.value_record_type = 'person'
			      AND value.value_record_id IN (SELECT id FROM persons)
			    )
			  )`); err != nil {
				return fmt.Errorf("copy organization attribute values: %w", err)
			}
		}
	}
	if options.IncludeAttributes || options.IncludeProfiles {
		if err := copySubsetInferenceRevisions(ctx, tx); err != nil {
			return err
		}
	}
	if err := copyPersonMergePackets(ctx, tx, options, result); err != nil {
		return err
	}
	if err := copyPersonDisplayNameMergeOwners(ctx, tx); err != nil {
		return err
	}
	// Every table a native vCard mapping can own a row in — profile
	// components, relationships, employments, attribute values — has been
	// copied or deliberately skipped by now, so this is the first point at
	// which a mapping's owner being absent means the subset left it behind.
	if options.IncludeProfiles && options.IncludeVCardResources {
		if err := releaseVCardMappingsToMissingOwners(ctx, tx); err != nil {
			return err
		}
	}

	if err := copyByNameWithCommunicationServiceMap(ctx, tx, "participant_identifiers",
		`participant_id IN (SELECT id FROM participants)`); err != nil {
		return fmt.Errorf("copy participant_identifiers: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO conversation_participants
		SELECT * FROM src.conversation_participants
		WHERE conversation_id IN (SELECT id FROM conversations)
		  AND participant_id IN (SELECT id FROM participants)`); err != nil {
		return fmt.Errorf("copy conversation_participants: %w", err)
	}

	return nil
}

type subsetServiceReference struct {
	table string
	where string
}

// copyParticipantLinks copies the link forest by name. The identity-match
// ownership column was added to upgraded databases after created_at, while a
// fresh schema declares it before created_at; a positional copy would swap
// those values. Ownership is profile metadata, so omit it when profiles are
// not requested even if the source has the column.
func copyParticipantLinks(ctx context.Context, tx *sql.Tx, includeProfiles bool) error {
	hasCandidateOwner, err := SourceColumnExists(
		ctx,
		tx, "participant_links", "identity_match_candidate_id",
	)
	if err != nil {
		return err
	}
	ownerExpression := "NULL"
	if includeProfiles && hasCandidateOwner {
		ownerExpression = "source_row.identity_match_candidate_id"
	}
	_, err = tx.ExecContext(ctx, fmt.Sprintf(`
		INSERT INTO participant_links (
			participant_a, participant_b, identity_match_candidate_id, created_at
		)
		SELECT source_row.participant_a, source_row.participant_b, %s,
		       source_row.created_at
		FROM src.participant_links source_row
		WHERE source_row.participant_a IN (SELECT id FROM participants)
		  AND source_row.participant_b IN (SELECT id FROM participants)`,
		ownerExpression,
	))
	return err
}

const subsetSourceIdentityMatchCandidateWhere = `(
	(left_kind = 'participant' AND left_id IN (SELECT id FROM participants))
	OR (left_kind = 'person' AND left_id IN (SELECT id FROM persons))
	OR (left_kind = 'observation' AND left_id IN (
		SELECT id FROM src.participant_contact_observations
		WHERE participant_id IN (SELECT id FROM participants)
	))
	OR (left_kind = 'contact_point' AND left_id IN (
		SELECT id FROM src.person_contact_points
		WHERE person_id IN (SELECT id FROM persons)
	))
) AND (
	(right_kind = 'participant' AND right_id IN (SELECT id FROM participants))
	OR (right_kind = 'person' AND right_id IN (SELECT id FROM persons))
	OR (right_kind = 'observation' AND right_id IN (
		SELECT id FROM src.participant_contact_observations
		WHERE participant_id IN (SELECT id FROM participants)
	))
	OR (right_kind = 'contact_point' AND right_id IN (
		SELECT id FROM src.person_contact_points
		WHERE person_id IN (SELECT id FROM persons)
	))
)`

// reconcileSubsetCommunicationServices copies every service referenced by a
// row that will cross the subset boundary. Service IDs are database-local, so
// the destination resolves them through the immutable slug and records an
// explicit source-to-destination map for the dependent row copies.
func reconcileSubsetCommunicationServices(ctx context.Context, tx *sql.Tx, includeProfiles bool) error {
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE selected_profile_services (
		source_id INTEGER PRIMARY KEY
	)`); err != nil {
		return fmt.Errorf("create selected profile services: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE selected_profile_service_map (
		source_id INTEGER PRIMARY KEY,
		destination_id INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("create profile service map: %w", err)
	}

	references := []subsetServiceReference{
		{table: "participant_identifiers", where: `participant_id IN (SELECT id FROM participants)`},
	}
	if includeProfiles {
		references = append(references,
			subsetServiceReference{
				table: "person_contact_points",
				where: `person_id IN (SELECT id FROM persons)`,
			},
			subsetServiceReference{
				table: "participant_contact_observations",
				where: `participant_id IN (SELECT id FROM participants)`,
			},
			subsetServiceReference{
				table: personmerge.IdentityMatchCandidatesTableName,
				where: subsetSourceIdentityMatchCandidateWhere,
			},
		)
		hasEmployments, err := SourceTableExists(ctx, tx, "employments")
		if err != nil {
			return fmt.Errorf("check employment schema: %w", err)
		}
		if hasEmployments {
			references = append(references, subsetServiceReference{
				table: "organization_contact_points",
				where: `organization_id IN (
					SELECT DISTINCT organization_id FROM src.employments
					WHERE person_id IN (SELECT id FROM persons)
				)`,
			})
		}
	}
	for _, reference := range references {
		hasServiceID, err := SourceColumnExists(ctx, tx, reference.table, "service_id")
		if err != nil {
			return fmt.Errorf("check %s service column: %w", reference.table, err)
		}
		if !hasServiceID {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO selected_profile_services (source_id)
			SELECT service_id FROM src.`+reference.table+`
			WHERE `+reference.where+` AND service_id IS NOT NULL`); err != nil {
			return fmt.Errorf("select %s services: %w", reference.table, err)
		}
	}

	hasServices, err := SourceTableExists(ctx, tx, "communication_services")
	if err != nil {
		return fmt.Errorf("check communication service schema: %w", err)
	}
	if !hasServices {
		var selected int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM selected_profile_services`).Scan(&selected); err != nil {
			return fmt.Errorf("count referenced communication services: %w", err)
		}
		if selected != 0 {
			return errors.New("copy communication services: source catalog is missing")
		}
		return nil
	}
	var missing int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*)
		FROM selected_profile_services selected
		LEFT JOIN src.communication_services service ON service.id = selected.source_id
		WHERE service.id IS NULL`).Scan(&missing); err != nil {
		return fmt.Errorf("check referenced communication services: %w", err)
	}
	if missing != 0 {
		return fmt.Errorf("copy communication services: %d referenced services are missing", missing)
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO communication_services (
			slug, display_label, scope_policy, default_scope_kind,
			normalization, normalization_version, uri_scheme,
			profile_url_template, is_system, is_active, created_at, updated_at
		)
		SELECT service.slug, service.display_label, service.scope_policy,
			service.default_scope_kind, service.normalization,
			service.normalization_version, service.uri_scheme,
			service.profile_url_template, service.is_system, service.is_active,
			service.created_at, service.updated_at
		FROM src.communication_services service
		JOIN selected_profile_services selected ON selected.source_id = service.id
		ON CONFLICT(slug) DO UPDATE SET
			display_label = excluded.display_label,
			scope_policy = excluded.scope_policy,
			default_scope_kind = excluded.default_scope_kind,
			normalization = excluded.normalization,
			normalization_version = excluded.normalization_version,
			uri_scheme = excluded.uri_scheme,
			profile_url_template = excluded.profile_url_template,
			is_system = excluded.is_system,
			is_active = excluded.is_active,
			created_at = excluded.created_at,
			updated_at = excluded.updated_at`); err != nil {
		return fmt.Errorf("copy communication services: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO selected_profile_service_map (source_id, destination_id)
		SELECT source.id, destination.id
		FROM src.communication_services source
		JOIN selected_profile_services selected ON selected.source_id = source.id
		JOIN communication_services destination ON destination.slug = source.slug`); err != nil {
		return fmt.Errorf("map communication services: %w", err)
	}

	hasAliases, err := SourceTableExists(ctx, tx, "communication_service_aliases")
	if err != nil {
		return fmt.Errorf("check communication service alias schema: %w", err)
	}
	if hasAliases {
		if _, err := tx.ExecContext(ctx, `INSERT INTO communication_service_aliases (alias, service_id)
			SELECT alias.alias, service_map.destination_id
			FROM src.communication_service_aliases alias
			JOIN selected_profile_service_map service_map
			  ON service_map.source_id = alias.service_id
			ON CONFLICT(alias) DO UPDATE SET service_id = excluded.service_id`); err != nil {
			return fmt.Errorf("copy communication service aliases: %w", err)
		}
	}
	hasDiscoveries, err := SourceTableExists(ctx, tx, "communication_service_discoveries")
	if err != nil {
		return fmt.Errorf("check communication service discovery schema: %w", err)
	}
	if hasDiscoveries {
		if _, err := tx.ExecContext(ctx, `INSERT INTO communication_service_discoveries (
				service_id, provider, discovery_kind
			)
			SELECT service_map.destination_id, discovery.provider, discovery.discovery_kind
			FROM src.communication_service_discoveries discovery
			JOIN selected_profile_service_map service_map
			  ON service_map.source_id = discovery.service_id
			ON CONFLICT(service_id, provider, discovery_kind) DO NOTHING`); err != nil {
			return fmt.Errorf("copy communication service discoveries: %w", err)
		}
	}
	return nil
}

// copySubsetRelationships mirrors the source's relationship type catalog and
// copies the curated relationship data of copied persons. Types reconcile
// through universal_id because the destination schema is seeded with its own
// local ids; edges are copied only when both endpoints crossed the subset
// boundary; and the decision ledger keeps its rows, so a re-import into the
// subset honors the same decisions the source recorded — including deletion
// tombstones. References that did not cross the boundary (a matched person or
// accepted edge outside the subset) are cleared exactly as the live schema
// clears them on deletion.
func copySubsetRelationships(ctx context.Context, tx *sql.Tx) error {
	hasRelationships, err := SourceTableExists(ctx, tx, "relationship_types")
	if err != nil {
		return fmt.Errorf("check relationship schema: %w", err)
	}
	if !hasRelationships {
		return nil
	}
	// The destination holds only its own freshly seeded rows with nothing
	// referencing them, so clearing every vCard mapping first lets the
	// mirrored source values land without transient unique collisions (the
	// source may have moved a mapping between types).
	if _, err := tx.ExecContext(ctx, `UPDATE relationship_types SET vcard_related_type = NULL`); err != nil {
		return fmt.Errorf("clear destination relationship type mappings: %w", err)
	}
	// inverse_type_id is remapped inline because SQLite evaluates CHECK
	// constraints on the candidate row before conflict resolution: the
	// non-canonical 'child' candidate needs a non-NULL inverse even when it
	// resolves to the DO UPDATE path.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO relationship_types (
		    universal_id, slug, forward_label, reverse_label,
		    is_symmetric, is_canonical, inverse_type_id, vcard_related_type,
		    color, icon, description, ownership, is_deletable,
		    revision, created_at, updated_at
		)
		SELECT
		    source_type.universal_id, source_type.slug,
		    source_type.forward_label, source_type.reverse_label,
		    source_type.is_symmetric, source_type.is_canonical,
		    (
		        SELECT destination_inverse.id
		        FROM src.relationship_types source_inverse
		        JOIN relationship_types destination_inverse
		          ON destination_inverse.universal_id = source_inverse.universal_id
		        WHERE source_inverse.id = source_type.inverse_type_id
		    ),
		    source_type.vcard_related_type,
		    source_type.color, source_type.icon, source_type.description,
		    source_type.ownership, source_type.is_deletable,
		    source_type.revision, source_type.created_at, source_type.updated_at
		FROM src.relationship_types source_type
		WHERE TRUE
		ON CONFLICT(universal_id) DO UPDATE SET
		    slug = excluded.slug,
		    forward_label = excluded.forward_label,
		    reverse_label = excluded.reverse_label,
		    is_symmetric = excluded.is_symmetric,
		    is_canonical = excluded.is_canonical,
		    vcard_related_type = excluded.vcard_related_type,
		    color = excluded.color,
		    icon = excluded.icon,
		    description = excluded.description,
		    ownership = excluded.ownership,
		    is_deletable = excluded.is_deletable,
		    revision = excluded.revision,
		    created_at = excluded.created_at,
		    updated_at = excluded.updated_at`); err != nil {
		return fmt.Errorf("copy relationship types: %w", err)
	}
	// inverse_type_id is a database-local key; relink it through universal_id
	// once every type row exists. Destination-only seeds (absent from an older
	// source) keep their own links.
	if _, err := tx.ExecContext(ctx, `
		UPDATE relationship_types
		SET inverse_type_id = (
		    SELECT destination_inverse.id
		    FROM src.relationship_types source_type
		    JOIN src.relationship_types source_inverse
		      ON source_inverse.id = source_type.inverse_type_id
		    JOIN relationship_types destination_inverse
		      ON destination_inverse.universal_id = source_inverse.universal_id
		    WHERE source_type.universal_id = relationship_types.universal_id
		)
		WHERE EXISTS (
		    SELECT 1 FROM src.relationship_types source_type
		    WHERE source_type.universal_id = relationship_types.universal_id
		)`); err != nil {
		return fmt.Errorf("link relationship type inverses: %w", err)
	}
	// source_resource_uid arrived after the relationship tables; a source
	// that predates it has no column to read, and its rows carry no resource.
	edgeResourceUID, err := sourceColumnExpression(
		ctx,
		tx, personmerge.PersonRelationshipsTableName, "source_resource_uid", "edge")
	if err != nil {
		return err
	}
	reviewResourceUID, err := sourceColumnExpression(
		ctx,
		tx, "person_relationship_reviews", "source_resource_uid", "review")
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO person_relationships (
		    id, source_person_id, target_person_id, relationship_type_id,
		    start_year, start_month, start_day, end_year, end_month, end_day,
		    status, notes, source, source_ref, source_resource_uid, confidence,
		    vcard_property, vcard_group, vcard_prop_id, vcard_pid, vcard_altid,
		    created_by, updated_by, revision, created_at, updated_at
		)
		SELECT
		    edge.id, edge.source_person_id, edge.target_person_id,
		    destination_type.id,
		    edge.start_year, edge.start_month, edge.start_day,
		    edge.end_year, edge.end_month, edge.end_day,
		    edge.status, edge.notes, edge.source, edge.source_ref,
		    `+edgeResourceUID+`, edge.confidence,
		    edge.vcard_property, edge.vcard_group, edge.vcard_prop_id,
		    edge.vcard_pid, edge.vcard_altid,
		    edge.created_by, edge.updated_by, edge.revision,
		    edge.created_at, edge.updated_at
		FROM src.person_relationships edge
		JOIN src.relationship_types source_type
		  ON source_type.id = edge.relationship_type_id
		JOIN relationship_types destination_type
		  ON destination_type.universal_id = source_type.universal_id
		WHERE edge.source_person_id IN (SELECT id FROM persons)
		  AND edge.target_person_id IN (SELECT id FROM persons)`); err != nil {
		return fmt.Errorf("copy person relationships: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO person_relationship_reviews (
		    id, person_id, raw_related_value, raw_related_type, value_kind,
		    matched_person_id, accepted_relationship_id, status, source,
		    source_ref, source_resource_uid, vcard_property, vcard_group,
		    vcard_prop_id, vcard_pid, vcard_altid, created_by, reviewed_by,
		    reviewed_at, created_at, updated_at
		)
		SELECT
		    review.id, review.person_id, review.raw_related_value,
		    review.raw_related_type, review.value_kind,
		    CASE WHEN review.matched_person_id IN (SELECT id FROM persons)
		         THEN review.matched_person_id END,
		    CASE WHEN review.accepted_relationship_id IN (SELECT id FROM person_relationships)
		         THEN review.accepted_relationship_id END,
		    review.status, review.source, review.source_ref,
		    `+reviewResourceUID+`,
		    review.vcard_property, review.vcard_group, review.vcard_prop_id,
		    review.vcard_pid, review.vcard_altid,
		    review.created_by, review.reviewed_by, review.reviewed_at,
		    review.created_at, review.updated_at
		FROM src.person_relationship_reviews review
		WHERE review.person_id IN (SELECT id FROM persons)`); err != nil {
		return fmt.Errorf("copy person relationship reviews: %w", err)
	}
	return nil
}

// copyEmploymentData copies the employments of copied people together with
// the organizations those employments reference and the organizations'
// profile rows. Employment history is curated person data, so it rides the
// same IncludeProfiles opt-in as structured person profiles. Employments
// cannot reference merged organizations, so the copied organizations never
// need a merge-redirect closure.
func copyEmploymentData(ctx context.Context, tx *sql.Tx, result *Result) error {
	hasEmployments, err := SourceTableExists(ctx, tx, "employments")
	if err != nil {
		return fmt.Errorf("check employment schema: %w", err)
	}
	if !hasEmployments {
		return nil
	}
	organizationsCopied, err := ByName(ctx, tx, "organizations", `id IN (
			SELECT DISTINCT organization_id FROM src.employments
			WHERE person_id IN (SELECT id FROM persons)
		)`)
	if err != nil {
		return fmt.Errorf("copy organizations: %w", err)
	}
	if result.Organizations, err = organizationsCopied.RowsAffected(); err != nil {
		return fmt.Errorf("organizations rows affected: %w", err)
	}
	for _, table := range []string{
		"organization_names", "organization_identifiers",
		"organization_addresses", "organization_media",
		"organization_categories",
	} {
		if _, err := ByName(ctx, tx, table,
			`organization_id IN (SELECT id FROM organizations)`); err != nil {
			return fmt.Errorf("copy %s: %w", table, err)
		}
	}
	if err := copyByNameWithCommunicationServiceMap(ctx, tx, "organization_contact_points",
		`organization_id IN (SELECT id FROM organizations)`); err != nil {
		return fmt.Errorf("copy organization_contact_points: %w", err)
	}
	employmentsCopied, err := ByName(ctx, tx, "employments",
		`person_id IN (SELECT id FROM persons)`)
	if err != nil {
		return fmt.Errorf("copy employments: %w", err)
	}
	if result.Employments, err = employmentsCopied.RowsAffected(); err != nil {
		return fmt.Errorf("employments rows affected: %w", err)
	}
	return nil
}

// copySubsetInferenceRevisions preserves review debt for transferred profiles.
// Approval belongs to the source account and book, so it never crosses into
// the new archive. Missing or zero legacy state is backfilled after copying.
func copySubsetInferenceRevisions(ctx context.Context, tx *sql.Tx) error {
	exists, err := SourceTableExists(ctx, tx, "person_carddav_inference_state")
	if err != nil {
		return fmt.Errorf("check source inference review state: %w", err)
	}
	if !exists {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_carddav_inference_state (person_id, inference_revision)
        SELECT person_id, inference_revision FROM src.person_carddav_inference_state
        WHERE person_id IN (SELECT id FROM persons) AND inference_revision > 0`); err != nil {
		return fmt.Errorf("copy person inference review revisions: %w", err)
	}
	return nil
}

// copyPersonDisplayNameOwners restores the inferred name row that owns each
// copied display name. Retiring that row clears the display name it mirrors,
// so the link must survive the copy. When the owning row is not copied, the
// display name is an inferred profile value outside the subset; keeping it
// would publish it as a declared name, so it is dropped. Archives older than
// the link have no owned display names.
func copyPersonDisplayNameOwners(ctx context.Context, tx *sql.Tx) error {
	hasOwner, err := SourceColumnExists(ctx, tx, "persons", "display_name_source_name_id")
	if err != nil {
		return fmt.Errorf("check person display-name owner schema: %w", err)
	}
	if !hasOwner {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE persons SET display_name_source_name_id = (
			SELECT p.display_name_source_name_id FROM src.persons p WHERE p.id = persons.id
		)
		WHERE EXISTS (
			SELECT 1 FROM src.persons p
			JOIN person_names n ON n.id = p.display_name_source_name_id AND n.person_id = p.id
			WHERE p.id = persons.id
		)`); err != nil {
		return fmt.Errorf("copy person display-name owners: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE persons SET display_name = NULL
		WHERE display_name_source_name_id IS NULL
		  AND EXISTS (
			SELECT 1 FROM src.persons p
			WHERE p.id = persons.id AND p.display_name_source_name_id IS NOT NULL
		)`); err != nil {
		return fmt.Errorf("drop uncopied inferred display names: %w", err)
	}
	return nil
}

// copyPersonDisplayNameMergeOwners copies display_name_source_merge_id after
// person_merges has been populated so merge-inherited display names retain
// ownership when the owning merge packet is included in the subset.
func copyPersonDisplayNameMergeOwners(ctx context.Context, tx *sql.Tx) error {
	hasMergeOwner, err := SourceColumnExists(ctx, tx, "persons", "display_name_source_merge_id")
	if err != nil {
		return fmt.Errorf("check person display-name merge owner schema: %w", err)
	}
	if !hasMergeOwner {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE persons SET display_name_source_merge_id = (
			SELECT p.display_name_source_merge_id FROM src.persons p WHERE p.id = persons.id
		)
		WHERE EXISTS (
			SELECT 1 FROM src.persons p
			JOIN person_merges m ON m.id = p.display_name_source_merge_id AND m.current_person_id = p.id
			WHERE p.id = persons.id
		)`); err != nil {
		return fmt.Errorf("copy person display-name merge owners: %w", err)
	}
	return nil
}

func copyStructuredProfiles(ctx context.Context, tx *sql.Tx) (int64, error) {
	hasProfiles, err := SourceTableExists(ctx, tx, "person_names")
	if err != nil {
		return 0, fmt.Errorf("check structured profile schema: %w", err)
	}
	if !hasProfiles {
		return 0, nil
	}

	// Observations keep their source foreign key, even when that source had no
	// selected message. A complete copied profile must retain that provenance.
	sourceResult, err := ByName(ctx, tx, "sources", `id IN (
			SELECT DISTINCT source_id FROM src.participant_contact_observations
			WHERE participant_id IN (SELECT id FROM participants)
			  AND source_id IS NOT NULL
		) AND id NOT IN (SELECT id FROM sources)`)
	if err != nil {
		return 0, fmt.Errorf("copy structured profile sources: %w", err)
	}
	extraSources, err := sourceResult.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("structured profile sources rows affected: %w", err)
	}

	for _, table := range []string{
		"person_names", "person_addresses",
		"person_dates", "person_categories", "person_media",
		"person_fact_pin_events",
	} {
		if _, err := ByName(ctx, tx, table, `person_id IN (SELECT id FROM persons)`); err != nil {
			return 0, fmt.Errorf("copy %s: %w", table, err)
		}
	}
	if err := copyByNameWithCommunicationServiceMap(
		ctx,
		tx, "person_contact_points", `person_id IN (SELECT id FROM persons)`,
	); err != nil {
		return 0, fmt.Errorf("copy person_contact_points: %w", err)
	}
	if err := copyByNameWithCommunicationServiceMap(ctx, tx, "participant_contact_observations",
		`participant_id IN (SELECT id FROM participants)`); err != nil {
		return 0, fmt.Errorf("copy participant_contact_observations: %w", err)
	}
	if exists, err := SourceTableExists(ctx, tx, "participant_contact_observation_conversations"); err != nil {
		return 0, err
	} else if exists {
		if _, err := ByName(ctx, tx, "participant_contact_observation_conversations", `observation_id IN (SELECT id FROM participant_contact_observations) AND conversation_id IN (SELECT id FROM conversations)`); err != nil {
			return 0, fmt.Errorf("copy observation room support: %w", err)
		}
	}
	hasCandidates, err := SourceTableExists(ctx, tx, personmerge.IdentityMatchCandidatesTableName)
	if err != nil {
		return 0, fmt.Errorf("check identity match candidate schema: %w", err)
	}
	if hasCandidates {
		if err := copyByNameWithCommunicationServiceMap(
			ctx,
			tx, personmerge.IdentityMatchCandidatesTableName, subsetSourceIdentityMatchCandidateWhere,
		); err != nil {
			return 0, fmt.Errorf("copy identity_match_candidates: %w", err)
		}
		hasEvidence, err := SourceTableExists(ctx, tx, personmerge.IdentityMatchEvidenceTableName)
		if err != nil {
			return 0, fmt.Errorf("check identity match evidence schema: %w", err)
		}
		if hasEvidence {
			if _, err := ByName(ctx, tx, personmerge.IdentityMatchEvidenceTableName,
				`candidate_id IN (SELECT id FROM identity_match_candidates)`); err != nil {
				return 0, fmt.Errorf("copy identity_match_evidence: %w", err)
			}
		}

		supportTables := []struct {
			table      string
			ownerTable string
			ownerKey   string
		}{
			{
				table: personmerge.IdentityMatchCandidateSourcesTableName, ownerTable: personmerge.IdentityMatchCandidatesTableName,
				ownerKey: "candidate_id",
			},
			{
				table: personmerge.IdentityMatchEvidenceSourcesTableName, ownerTable: personmerge.IdentityMatchEvidenceTableName,
				ownerKey: "evidence_id",
			},
		}
		for _, support := range supportTables {
			hasSupport, err := SourceTableExists(ctx, tx, support.table)
			if err != nil {
				return 0, fmt.Errorf("check %s schema: %w", support.table, err)
			}
			if !hasSupport {
				continue
			}
			// Archives upgraded before source-support provenance existed
			// carry conservative associations to every source. They keep
			// source-removal cleanup safe, but must not pull unrelated source
			// metadata into a shared subset. Explicit rows may expand the
			// subset's source set; conservative rows are retained only when
			// their source is already present for another reason.
			hasConservativeMarker, err := SourceColumnExists(
				ctx,
				tx, support.table, "is_conservative",
			)
			if err != nil {
				return 0, fmt.Errorf("check %s provenance schema: %w", support.table, err)
			}
			if !hasConservativeMarker {
				continue
			}
			ownerWhere := support.ownerKey + ` IN (SELECT id FROM ` + support.ownerTable + `)`
			explicitSupportWhere := ownerWhere + `
				AND is_conservative = FALSE`
			sourceResult, err := ByName(ctx, tx, "sources", `id IN (
				SELECT source_id FROM src.`+support.table+`
				WHERE `+explicitSupportWhere+`
			) AND id NOT IN (SELECT id FROM sources)`)
			if err != nil {
				return 0, fmt.Errorf("copy %s sources: %w", support.table, err)
			}
			copiedSources, err := sourceResult.RowsAffected()
			if err != nil {
				return 0, fmt.Errorf("%s sources rows affected: %w", support.table, err)
			}
			extraSources += copiedSources
			if _, err := ByName(ctx, tx, support.table,
				ownerWhere+`
					 AND source_id IN (SELECT id FROM sources)`); err != nil {
				return 0, fmt.Errorf("copy %s: %w", support.table, err)
			}
		}
	}
	return extraSources, nil
}

// copyVCardResourceEnvelopes copies the native vCard resources of people
// already inside the subset. Callers gate it on IncludeVCardResources: an
// envelope body is opaque here, so the person boundary is the only boundary
// this copy can enforce over its contents. The source-table checks retain
// compatibility with archives created before the envelope and retired-UID
// tables existed.
func copyVCardResourceEnvelopes(ctx context.Context, tx *sql.Tx) error {
	hasEnvelopes, err := SourceTableExists(ctx, tx, "vcard_resource_envelopes")
	if err != nil {
		return fmt.Errorf("check vCard resource envelope schema: %w", err)
	}
	if hasEnvelopes {
		if _, err := ByName(ctx, tx, "vcard_resource_envelopes",
			`person_id IN (SELECT id FROM persons)`); err != nil {
			return fmt.Errorf("copy vCard resource envelopes: %w", err)
		}
	}

	hasAliases, err := SourceTableExists(ctx, tx, "person_uid_aliases")
	if err != nil {
		return fmt.Errorf("check retired person UID alias schema: %w", err)
	}
	if hasAliases {
		if _, err := ByName(ctx, tx, "person_uid_aliases",
			`surviving_person_id IN (SELECT id FROM persons)`); err != nil {
			return fmt.Errorf("copy retired person UID aliases: %w", err)
		}
	}
	return nil
}

// vcardMappingOwnerTables are the tables a native vCard mapping may name as
// the owner of an occurrence, matching the projection's owner fields in
// internal/vcardmap. Every one of them has an integer id primary key. A mapping
// on a table not listed here is left as it is. Keep derived chat mappings
// even if the observation was excluded. Releasing them as unmanaged residue
// would bypass the destination book's opt-in on the next projection.
var vcardMappingOwnerTables = map[string]struct{}{
	"participants": {}, "persons": {}, "person_names": {}, "person_contact_points": {},
	"person_addresses": {}, "person_dates": {}, "person_categories": {},
	"person_media": {}, "person_attribute_values": {}, "employments": {},
	personmerge.PersonRelationshipsTableName: {}, "person_relationship_reviews": {},
}

// releaseVCardMappingsToMissingOwners drops, from every copied envelope, the
// native mappings whose owner rows the subset did not copy — an edge to a
// person outside it, an attribute value the options excluded — and returns
// their occurrences to the residue. The body is copied verbatim; only the
// metadata's claim of ownership goes, so a later projection sees an unmanaged
// occurrence to keep rather than a stale owner whose occurrence it retires. It
// must run only after every owner table has been copied.
func releaseVCardMappingsToMissingOwners(ctx context.Context, tx *sql.Tx) error {
	copied, err := listCopiedVCardEnvelopeMetadata(ctx, tx)
	if err != nil {
		return err
	}
	for _, envelope := range copied {
		if err := releaseEnvelopeMappingsToMissingOwners(ctx, tx, envelope.id, envelope.metadata); err != nil {
			return err
		}
	}
	return nil
}

type copiedVCardEnvelope struct {
	id       int64
	metadata string
}

// listCopiedVCardEnvelopeMetadata reads every copied envelope's metadata up
// front, so the mapping release below can update rows without a cursor open.
func listCopiedVCardEnvelopeMetadata(ctx context.Context, tx *sql.Tx) ([]copiedVCardEnvelope, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, resource_metadata FROM vcard_resource_envelopes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list copied vCard resource envelopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	copied := make([]copiedVCardEnvelope, 0)
	for rows.Next() {
		var envelope copiedVCardEnvelope
		if err := rows.Scan(&envelope.id, &envelope.metadata); err != nil {
			return nil, fmt.Errorf("scan copied vCard resource envelope: %w", err)
		}
		copied = append(copied, envelope)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list copied vCard resource envelopes: %w", err)
	}
	return copied, nil
}

func releaseEnvelopeMappingsToMissingOwners(ctx context.Context, tx *sql.Tx, id int64, metadata string) error {
	envelope, err := vcard.UnmarshalResourceMetadata([]byte(metadata))
	if err != nil {
		return fmt.Errorf("decode copied vCard resource envelope %d: %w", id, err)
	}
	kept := make([]vcard.NativeMapping, 0, len(envelope.NativeMappings))
	for _, mapping := range envelope.NativeMappings {
		present, err := vcardMappingOwnerCopied(ctx, tx, mapping)
		if err != nil {
			return fmt.Errorf("check owner of vCard resource envelope %d mapping: %w", id, err)
		}
		if present {
			kept = append(kept, mapping)
		}
	}
	if len(kept) == len(envelope.NativeMappings) {
		return nil
	}
	envelope.NativeMappings = kept
	envelope.Residue = vcard.ResidueWithMappings(envelope.PropertyTree, kept)
	updated, err := vcard.MarshalResourceMetadata(envelope)
	if err != nil {
		return fmt.Errorf("encode copied vCard resource envelope %d: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE vcard_resource_envelopes SET resource_metadata = ? WHERE id = ?`,
		string(updated), id); err != nil {
		return fmt.Errorf("release vCard resource envelope %d mappings: %w", id, err)
	}
	return nil
}

// vcardMappingOwnerCopied reports whether the mapping's owner row exists in
// the destination and still stands behind its occurrence. Owners on tables
// outside vcardMappingOwnerTables count as present, since nothing here can
// check them. A relationship review whose accepted edge this copy filtered
// out keeps its ledger row but will never reappear in a projection snapshot,
// so its mapping counts as released too.
func vcardMappingOwnerCopied(ctx context.Context, tx *sql.Tx, mapping vcard.NativeMapping) (bool, error) {
	if _, known := vcardMappingOwnerTables[mapping.Table]; !known {
		return true, nil
	}
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM `+mapping.Table+` WHERE id = ?`, mapping.RowID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if mapping.Table != "person_relationship_reviews" {
		return true, nil
	}
	var edgeCleared bool
	err = tx.QueryRowContext(ctx, `
		SELECT copied.accepted_relationship_id IS NULL
		   AND original.accepted_relationship_id IS NOT NULL
		FROM person_relationship_reviews copied
		JOIN src.person_relationship_reviews original ON original.id = copied.id
		WHERE copied.id = ?`, mapping.RowID).Scan(&edgeCleared)
	if err != nil {
		return false, fmt.Errorf("check copied review %d accepted edge: %w", mapping.RowID, err)
	}
	return !edgeCleared, nil
}

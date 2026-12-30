package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/tui/contactform"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

type fakePeopleAttributesBackend struct {
	peoplebrowser.Backend

	promoteRequests   []int64
	promoted          *store.Person
	promoteErr        error
	attributeRequests []int64
	attributePages    []*peoplebrowser.Attributes
	attributeErrs     []error
	createdFields     []peoplebrowser.NewField
	createdDefinition *store.AttributeDefinition
	createFieldErr    error
	setRequests       []peoplebrowser.SetAttributeRequest
	setWrites         []*store.PersonAttributeWrite
	setAttributeErrs  []error
}

func (b *fakePeopleAttributesBackend) Promote(
	_ context.Context, participantID int64,
) (*store.Person, error) {
	b.promoteRequests = append(b.promoteRequests, participantID)
	if b.promoteErr != nil {
		return nil, b.promoteErr
	}
	if b.promoted == nil {
		return nil, errors.New("missing promoted person fixture")
	}
	person := *b.promoted
	return &person, nil
}

func (b *fakePeopleAttributesBackend) ListAttributes(
	_ context.Context, personID int64,
) (*peoplebrowser.Attributes, error) {
	b.attributeRequests = append(b.attributeRequests, personID)
	if len(b.attributeErrs) > 0 {
		err := b.attributeErrs[0]
		b.attributeErrs = b.attributeErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if len(b.attributePages) == 0 {
		return &peoplebrowser.Attributes{PersonID: personID}, nil
	}
	page := b.attributePages[0]
	b.attributePages = b.attributePages[1:]
	return page, nil
}

func (b *fakePeopleAttributesBackend) CreateField(
	_ context.Context, field peoplebrowser.NewField,
) (*store.AttributeDefinition, error) {
	b.createdFields = append(b.createdFields, field)
	if b.createFieldErr != nil {
		return nil, b.createFieldErr
	}
	if b.createdDefinition == nil {
		return nil, errors.New("missing created definition fixture")
	}
	definition := *b.createdDefinition
	return &definition, nil
}

func (b *fakePeopleAttributesBackend) SetAttribute(
	_ context.Context, request peoplebrowser.SetAttributeRequest,
) (*store.PersonAttributeWrite, error) {
	b.setRequests = append(b.setRequests, clonePeopleSetRequest(request))
	if len(b.setAttributeErrs) > 0 {
		err := b.setAttributeErrs[0]
		b.setAttributeErrs = b.setAttributeErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if len(b.setWrites) == 0 {
		return &store.PersonAttributeWrite{}, nil
	}
	write := b.setWrites[0]
	b.setWrites = b.setWrites[1:]
	return write, nil
}

func clonePeopleSetRequest(request peoplebrowser.SetAttributeRequest) peoplebrowser.SetAttributeRequest {
	if request.Ordinal != nil {
		ordinal := *request.Ordinal
		request.Ordinal = &ordinal
	}
	if request.ExpectedValueID != nil {
		expected := *request.ExpectedValueID
		request.ExpectedValueID = &expected
	}
	return request
}

func peopleAttributesModel(
	backend peoplebrowser.Backend, groups ...peoplebrowser.AttributeGroup,
) Model {
	contact := tuitest.Person(7, "Attribute Person")
	contact.Profile = &query.PersonProfile{ID: 51, Revision: 2}
	model := peopleModel(backend)
	model.mode = modePeople
	model.presentationGeneration = 8
	model.peopleState.level = peopleLevelContact
	model.peopleState.tab = peopleTabAttributes
	model.peopleState.participantID = contact.ID
	model.peopleState.contact = &contact
	model.peopleState.attributes = &peoplebrowser.Attributes{PersonID: 51, Groups: groups}
	model.peopleState.attributesLoaded = true
	return model
}

func peopleValue(
	id, ordinal int64, definition store.AttributeDefinition, value store.AttributeValue,
) store.PersonAttributeValue {
	return store.PersonAttributeValue{
		ID: id, PersonID: 51, DefinitionID: definition.ID,
		DefinitionSlug: definition.Slug, Ordinal: ordinal, Value: value,
	}
}

var expectedPeopleFieldChoices = []struct {
	kind  peoplebrowser.FieldKind
	label string
}{
	{kind: peoplebrowser.FieldKindText, label: "Text"},
	{kind: peoplebrowser.FieldKindLongText, label: "Long text"},
	{kind: peoplebrowser.FieldKindNumber, label: "Number"},
	{kind: peoplebrowser.FieldKindCheckbox, label: "Checkbox"},
	{kind: peoplebrowser.FieldKindDate, label: "Date"},
	{kind: peoplebrowser.FieldKindDateTime, label: "Datetime"},
	{kind: peoplebrowser.FieldKindURL, label: "URL"},
	{kind: peoplebrowser.FieldKindEmail, label: "Email"},
	{kind: peoplebrowser.FieldKindPhone, label: "Phone"},
	{kind: peoplebrowser.FieldKindJSON, label: "JSON"},
}

func TestPeoplePromotionIsExplicitAndKeepsContactTab(t *testing.T) {
	assert := assert.New(t)
	backend := &fakePeopleAttributesBackend{
		promoted:       &store.Person{ID: 51, Revision: 1, ParticipantIDs: []int64{7}},
		attributePages: []*peoplebrowser.Attributes{{PersonID: 51}},
	}
	contact := tuitest.Person(7, "Observed Person")
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.level = peopleLevelContact
	model.peopleState.tab = peopleTabAttributes
	model.peopleState.participantID = contact.ID
	model.peopleState.contact = &contact

	model, cmd := sendKey(t, model, key('n'))
	assert.Nil(cmd)
	assert.Empty(backend.promoteRequests)
	assert.Equal(contactform.None, model.peopleState.form.Overlay)
	assert.Contains(model.peopleState.attributesNotice, "p")
	assert.Contains(tuitest.StripANSI(model.renderView()), "Press p")

	model, cmd = sendKey(t, model, keyEnter())
	assert.Nil(cmd)
	assert.Empty(backend.promoteRequests)
	assert.Contains(model.peopleState.attributesNotice, "p")

	originalTab := model.peopleState.tab
	model, cmd = sendKey(t, model, key('p'))
	loaded := tuitest.CommandMessage[peoplePromotedMsg](t, cmd)
	assert.Equal([]int64{7}, backend.promoteRequests)
	assert.Equal(originalTab, model.peopleState.tab)

	updated, reload := model.Update(loaded)
	model = asModel(t, updated)
	assert.Equal(originalTab, model.peopleState.tab)
	require.NotNil(t, model.peopleState.contact.Profile)
	assert.Equal(int64(51), model.peopleState.contact.Profile.ID)
	attributesLoaded := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload)
	assert.Equal([]int64{51}, backend.attributeRequests)
	model = sendMsg(t, model, attributesLoaded)
	assert.True(model.peopleState.attributesLoaded)
	assert.Equal(originalTab, model.peopleState.tab)
}

func TestPeoplePromotionBlocksTabChangesAndDuplicateRequest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleAttributesBackend{
		promoted:       &store.Person{ID: 51, Revision: 1, ParticipantIDs: []int64{7}},
		attributePages: []*peoplebrowser.Attributes{{PersonID: 51}},
	}
	contact := tuitest.Person(7, "Observed Person")
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.level = peopleLevelContact
	model.peopleState.tab = peopleTabAttributes
	model.peopleState.participantID = contact.ID
	model.peopleState.contact = &contact

	model, promote := sendKey(t, model, key('p'))
	requestID := model.peopleState.requestID
	loaded := tuitest.CommandMessage[peoplePromotedMsg](t, promote)
	require.Equal([]int64{7}, backend.promoteRequests)

	model, cmd := sendKey(t, model, keyTab())
	assert.Nil(cmd)
	assert.Equal(peopleTabAttributes, model.peopleState.tab)
	assert.Equal(requestID, model.peopleState.requestID)
	assert.True(model.peopleState.promoting)

	model, cmd = sendKey(t, model, keyShiftTab())
	assert.Nil(cmd)
	assert.Equal(peopleTabAttributes, model.peopleState.tab)
	assert.Equal(requestID, model.peopleState.requestID)
	assert.True(model.peopleState.promoting)

	model, duplicate := sendKey(t, model, key('p'))
	assert.Nil(duplicate)
	assert.Equal([]int64{7}, backend.promoteRequests)

	updated, reload := model.Update(loaded)
	model = asModel(t, updated)
	require.NotNil(model.peopleState.contact.Profile)
	assert.Equal(int64(51), model.peopleState.contact.Profile.ID)
	assert.Equal(peopleTabAttributes, model.peopleState.tab)
	attributesLoaded := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload)
	_ = sendMsg(t, model, attributesLoaded)
	assert.Equal([]int64{51}, backend.attributeRequests)
	assert.Equal([]int64{7}, backend.promoteRequests)
}

func TestPeoplePromotionResponseRejectsStaleContext(t *testing.T) {
	newModel := func() Model {
		contact := tuitest.Person(7, "Observed Person")
		model := peopleModel(&fakePeopleAttributesBackend{})
		model.mode = modePeople
		model.presentationGeneration = 10
		model.peopleState.level = peopleLevelContact
		model.peopleState.tab = peopleTabAttributes
		model.peopleState.participantID = contact.ID
		model.peopleState.contact = &contact
		model.peopleState.requestID = 4
		return model
	}
	base := peoplePromotedMsg{
		person: &store.Person{
			ID: 51, Revision: 1, ParticipantIDs: []int64{7},
		},
		participantID: 7, tab: peopleTabAttributes,
		requestID: 4, presentationGeneration: 10,
	}
	tests := []struct {
		name   string
		mutate func(*peoplePromotedMsg)
	}{
		{name: "presentation", mutate: func(msg *peoplePromotedMsg) { msg.presentationGeneration-- }},
		{name: "request", mutate: func(msg *peoplePromotedMsg) { msg.requestID-- }},
		{name: "participant", mutate: func(msg *peoplePromotedMsg) { msg.participantID++ }},
		{name: "person", mutate: func(msg *peoplePromotedMsg) {
			msg.person = &store.Person{ID: 52, ParticipantIDs: []int64{99}}
		}},
		{name: keyNameTab, mutate: func(msg *peoplePromotedMsg) { msg.tab = peopleTabOverview }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := newModel()
			msg := base
			tt.mutate(&msg)

			updated, cmd := model.Update(msg)
			model = asModel(t, updated)

			assert.Nil(t, cmd)
			assert.Nil(t, model.peopleState.contact.Profile)
		})
	}

	t.Run("valid", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		model := newModel()

		updated, reload := model.Update(base)
		model = asModel(t, updated)

		require.NotNil(reload)
		require.NotNil(model.peopleState.contact.Profile)
		assert.Equal(int64(51), model.peopleState.contact.Profile.ID)
		assert.Equal(peopleTabAttributes, model.peopleState.tab)
	})
}

func TestPeopleNewFieldFormContainsOnlyUserFacingFields(t *testing.T) {
	assert := assert.New(t)
	model := peopleAttributesModel(&fakePeopleAttributesBackend{})

	model, _ = sendKey(t, model, key('n'))
	assert.Equal(contactform.NewField, model.peopleState.form.Overlay)
	assert.Equal(contactform.FocusName, model.peopleState.form.FieldFocus)
	assert.True(model.peopleState.form.NameInput.Focused())

	view := tuitest.StripANSI(model.renderView())
	assert.Contains(view, "Name")
	assert.Contains(view, "Type")
	assert.Contains(view, "Cardinality")
	assert.Contains(view, "Save")
	assert.NotContains(view, "Slug")
	assert.NotContains(view, "slug")

	for _, focus := range []contactform.Focus{
		contactform.FocusType, contactform.FocusCardinality,
		contactform.FocusSave, contactform.FocusName,
	} {
		model, _ = sendKey(t, model, keyTab())
		assert.Equal(focus, model.peopleState.form.FieldFocus)
	}

	model, _ = sendKey(t, model, keyEsc())
	assert.Equal(contactform.None, model.peopleState.form.Overlay)
}

func TestPeopleNewFieldNameAcceptsVimLettersAndCursorEditing(t *testing.T) {
	model := peopleAttributesModel(&fakePeopleAttributesBackend{})
	model, _ = sendKey(t, model, key('n'))

	for _, character := range "hl" {
		model, _ = sendKey(t, model, key(character))
	}
	model, _ = sendKey(t, model, keyLeft())
	for _, character := range "jk" {
		model, _ = sendKey(t, model, key(character))
	}
	model, _ = sendKey(t, model, keyRight())
	for _, character := range " Relationship" {
		model, _ = sendKey(t, model, key(character))
	}

	assert.Equal(t, "hjkl Relationship", model.peopleState.form.NameInput.Value())
}

func TestPeopleNewFieldSelectsEverySupportedTypeAndCardinality(t *testing.T) {
	assert := assert.New(t)
	backend := &fakePeopleAttributesBackend{}
	model := peopleAttributesModel(backend)
	model, _ = sendKey(t, model, key('n'))
	model, _ = sendKey(t, model, keyTab())

	for index, want := range expectedPeopleFieldChoices {
		if index > 0 {
			model, _ = sendKey(t, model, keyRight())
		}
		assert.Equal(want.kind, model.peopleState.form.FieldKind())
		assert.Contains(tuitest.StripANSI(model.renderView()), "Type: ‹ "+want.label+" ›")
	}
	model, _ = sendKey(t, model, keyRight())
	assert.Equal(peoplebrowser.FieldKindText, model.peopleState.form.FieldKind(),
		"the approved ten choices must wrap directly back to Text")

	model, _ = sendKey(t, model, keyTab())
	assert.Equal(store.AttributeCardinalitySingle, model.peopleState.form.Cardinality())
	model, _ = sendKey(t, model, keyRight())
	assert.Equal(store.AttributeCardinalityMulti, model.peopleState.form.Cardinality())
	model, _ = sendKey(t, model, keyLeft())
	assert.Equal(store.AttributeCardinalitySingle, model.peopleState.form.Cardinality())
}

func TestPeopleNewFieldValidationKeepsDraft(t *testing.T) {
	assert := assert.New(t)
	backend := &fakePeopleAttributesBackend{}
	model := peopleAttributesModel(backend)
	model, _ = sendKey(t, model, key('n'))
	model.peopleState.form.FieldFocus = contactform.FocusSave

	model, cmd := sendKey(t, model, keyEnter())

	assert.Nil(cmd)
	assert.Empty(backend.createdFields)
	assert.Equal(contactform.NewField, model.peopleState.form.Overlay)
	assert.Contains(model.peopleState.form.Notice, "Name")
}

func TestPeopleNewFieldCreationOpensFirstValueForm(t *testing.T) {
	for index, choice := range expectedPeopleFieldChoices {
		t.Run(string(choice.kind), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			definitionInput, err := (peoplebrowser.NewField{
				Label: "Custom field", Kind: choice.kind,
				Cardinality: store.AttributeCardinalityMulti,
			}).DefinitionInput()
			require.NoError(err)
			definition := tuitest.EditableDefinition(
				"custom_field", "Custom field", definitionInput.ValueType,
				definitionInput.FieldType, store.AttributeCardinalityMulti,
			)
			backend := &fakePeopleAttributesBackend{createdDefinition: &definition}
			model := peopleAttributesModel(backend)
			model, _ = sendKey(t, model, key('n'))
			model.peopleState.form.NameInput.SetValue("Custom field")
			model.peopleState.form.FieldKindIndex = index
			model.peopleState.form.CardinalityIndex = 1
			model.peopleState.form.FieldFocus = contactform.FocusSave

			model, cmd := sendKey(t, model, keyEnter())
			created := tuitest.CommandMessage[peopleFieldCreatedMsg](t, cmd)
			require.Len(backend.createdFields, 1)
			assert.Equal(peoplebrowser.NewField{
				Label: "Custom field", Kind: choice.kind,
				Cardinality: store.AttributeCardinalityMulti,
			}, backend.createdFields[0])

			updated, _ := model.Update(created)
			model = asModel(t, updated)
			assert.Equal(contactform.AttributeValue, model.peopleState.form.Overlay)
			require.NotNil(model.peopleState.form.Definition)
			assert.Equal("custom_field", model.peopleState.form.Definition.Slug)
			assert.Equal(int64(0), model.peopleState.form.Ordinal)
			assert.False(model.peopleState.form.Editing)
		})
	}
}

func TestPeopleAttributeEnterAddsEmptyOrAdditionalValueAndEditUsesSelection(t *testing.T) {
	single := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	multi := tuitest.EditableDefinition(
		"score", "Score", store.AttributeValueReal,
		store.AttributeFieldText, store.AttributeCardinalityMulti,
	)
	multi.ID = 10
	multiValues := []store.PersonAttributeValue{
		peopleValue(20, 0, multi, store.AttributeValue{Type: store.AttributeValueReal, Real: new(1.5)}),
		peopleValue(22, 2, multi, store.AttributeValue{Type: store.AttributeValueReal, Real: new(3.5)}),
	}
	backend := &fakePeopleAttributesBackend{}

	t.Run("empty field", func(t *testing.T) {
		model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{Definition: single})
		model, _ = sendKey(t, model, keyEnter())
		assert.Equal(t, contactform.AttributeValue, model.peopleState.form.Overlay)
		assert.False(t, model.peopleState.form.Editing)
		assert.Zero(t, model.peopleState.form.Ordinal)
	})

	t.Run("multiple field lets the store allocate a new ordinal", func(t *testing.T) {
		require := require.New(t)
		model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
			Definition: multi, Current: multiValues,
		})
		model, _ = sendKey(t, model, keyEnter())
		assert.Equal(t, contactform.AttributeValue, model.peopleState.form.Overlay)
		assert.False(t, model.peopleState.form.Editing)
		model.peopleState.form.ValueInput.SetValue("4.5")

		model, cmd := sendKey(t, model, keyEnter())
		_ = tuitest.CommandMessage[peopleAttributeSetMsg](t, cmd)

		require.Len(backend.setRequests, 1)
		assert.Nil(t, backend.setRequests[0].Ordinal)
	})

	t.Run("selected value edits with compare and swap", func(t *testing.T) {
		assert := assert.New(t)
		model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
			Definition: multi, Current: multiValues,
		})
		model.peopleState.attributeCursor = 2 // field row, ordinal 0, ordinal 2
		model, _ = sendKey(t, model, key('e'))
		assert.Equal(contactform.AttributeValue, model.peopleState.form.Overlay)
		assert.True(model.peopleState.form.Editing)
		assert.Equal(int64(22), model.peopleState.form.ExpectedValueID)
		assert.Equal(int64(2), model.peopleState.form.Ordinal)
		assert.Equal("3.5", model.peopleState.form.Draft)
	})
}

func TestPeopleAttributeSingleExistingValueRequiresExplicitEdit(t *testing.T) {
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	model := peopleAttributesModel(&fakePeopleAttributesBackend{}, peoplebrowser.AttributeGroup{
		Definition: definition,
		Current: []store.PersonAttributeValue{
			peopleValue(30, 0, definition, tuitest.TextValue("old")),
		},
	})

	model, cmd := sendKey(t, model, keyEnter())

	assert.Nil(t, cmd)
	assert.Equal(t, contactform.None, model.peopleState.form.Overlay)
	assert.Contains(t, model.peopleState.attributesNotice, "e")
}

func TestPeopleAttributeUnsupportedDefinitionStaysReadOnly(t *testing.T) {
	assert := assert.New(t)
	definition := tuitest.EditableDefinition(
		"contact_frequency", "Contact frequency", store.AttributeValueInteger,
		store.AttributeFieldDuration, store.AttributeCardinalitySingle,
	)
	model := peopleAttributesModel(&fakePeopleAttributesBackend{}, peoplebrowser.AttributeGroup{
		Definition: definition,
	})

	model, cmd := sendKey(t, model, keyEnter())

	assert.Nil(cmd)
	assert.Equal(contactform.None, model.peopleState.form.Overlay)
	assert.Contains(model.peopleState.attributesNotice, "read-only")
	assert.Contains(tuitest.StripANSI(model.renderView()), "read-only")
}

func TestPeopleAttributeEditUsesCASAndReloadsWithoutDirectMutation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	oldValue := peopleValue(40, 0, definition, tuitest.TextValue("old server value"))
	newValue := peopleValue(41, 0, definition, tuitest.TextValue("new server value"))
	backend := &fakePeopleAttributesBackend{
		setWrites: []*store.PersonAttributeWrite{{Value: &newValue, Superseded: &oldValue}},
		attributePages: []*peoplebrowser.Attributes{{
			PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{
				Definition: definition, Current: []store.PersonAttributeValue{newValue},
			}},
		}},
	}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
		Definition: definition, Current: []store.PersonAttributeValue{oldValue},
	})
	model.peopleState.attributeCursor = 1
	model, _ = sendKey(t, model, key('e'))
	model.peopleState.form.Draft = "my draft"
	model.peopleState.form.ValueInput.SetValue("my draft")

	model, cmd := sendKey(t, model, keyEnter())
	set := tuitest.CommandMessage[peopleAttributeSetMsg](t, cmd)
	require.Len(backend.setRequests, 1)
	request := backend.setRequests[0]
	assert.Equal(int64(51), request.PersonID)
	assert.Equal("nickname", request.Slug)
	require.NotNil(request.Ordinal)
	assert.Equal(int64(0), *request.Ordinal)
	require.NotNil(request.ExpectedValueID)
	assert.Equal(int64(40), *request.ExpectedValueID)
	assert.Equal(tuitest.TextValue("my draft"), request.Value)

	updated, reload := model.Update(set)
	model = asModel(t, updated)
	assert.Equal(contactform.None, model.peopleState.form.Overlay)
	require.Len(model.peopleState.attributes.Groups[0].Current, 1)
	assert.Equal(int64(40), model.peopleState.attributes.Groups[0].Current[0].ID)
	assert.Equal("old server value", *model.peopleState.attributes.Groups[0].Current[0].Value.Text)

	loaded := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.attributes.Groups[0].Current, 1)
	assert.Equal(int64(41), model.peopleState.attributes.Groups[0].Current[0].ID)
	assert.Equal("new server value", *model.peopleState.attributes.Groups[0].Current[0].Value.Text)
}

func TestPeopleAttributeStaleConflictKeepsDraftAndRequiresResubmit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	oldValue := peopleValue(40, 0, definition, tuitest.TextValue("old server value"))
	conflictValue := peopleValue(42, 0, definition, tuitest.TextValue("conflict payload value"))
	currentValue := peopleValue(43, 0, definition, tuitest.TextValue("current server value"))
	backend := &fakePeopleAttributesBackend{
		setAttributeErrs: []error{peoplebrowser.StaleValueError{
			CurrentValueID: 42, CurrentValue: &conflictValue,
		}},
		attributePages: []*peoplebrowser.Attributes{{
			PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{
				Definition: definition, Current: []store.PersonAttributeValue{currentValue},
			}},
		}},
	}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
		Definition: definition, Current: []store.PersonAttributeValue{oldValue},
	})
	model.peopleState.attributeCursor = 1
	model, _ = sendKey(t, model, key('e'))
	model.peopleState.form.Draft = "new draft"
	model.peopleState.form.ValueInput.SetValue("new draft")

	model, cmd := sendKey(t, model, keyEnter())
	stale := tuitest.CommandMessage[peopleAttributeSetMsg](t, cmd)
	updated, reload := model.Update(stale)
	model = asModel(t, updated)

	assert.Equal(contactform.AttributeValue, model.peopleState.form.Overlay)
	assert.Equal("new draft", model.peopleState.form.Draft)
	assert.Equal("new draft", model.peopleState.form.ValueInput.Value())
	assert.Equal(int64(42), model.peopleState.form.ExpectedValueID)
	assert.True(model.peopleState.form.StaleReloadPending)
	assert.Empty(model.peopleState.form.ServerValue)
	assert.Contains(model.peopleState.form.Notice, "changed")
	assert.Contains(tuitest.StripANSI(model.renderView()), "new draft")
	assert.NotContains(tuitest.StripANSI(model.renderView()), "old server value")
	assert.NotContains(tuitest.StripANSI(model.renderView()), "Server:")
	assert.Len(backend.setRequests, 1)
	requestID := model.peopleState.requestID

	model, blockedSubmit := sendKey(t, model, keyEnter())
	assert.Nil(blockedSubmit)
	assert.Equal(requestID, model.peopleState.requestID)
	assert.Len(backend.setRequests, 1, "Enter cannot write before stale reload completes")

	loaded := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload)
	model = sendMsg(t, model, loaded)
	assert.Equal("new draft", model.peopleState.form.Draft)
	assert.Equal("current server value", model.peopleState.form.ServerValue)
	assert.Equal(int64(43), model.peopleState.form.ExpectedValueID)
	assert.False(model.peopleState.form.StaleReloadPending)
	assert.Contains(tuitest.StripANSI(model.renderView()), "Server: current server value")
	assert.Contains(tuitest.StripANSI(model.renderView()), "Draft:  new draft")
	assert.Len(backend.setRequests, 1, "reload must not resubmit the preserved draft")

	model, secondSubmit := sendKey(t, model, keyEnter())
	_ = tuitest.CommandMessage[peopleAttributeSetMsg](t, secondSubmit)
	require.Len(backend.setRequests, 2)
	require.NotNil(backend.setRequests[1].ExpectedValueID)
	assert.Equal(int64(43), *backend.setRequests[1].ExpectedValueID)
	assert.Equal("new draft", *backend.setRequests[1].Value.Text)
}

func TestPeopleAttributeStaleConflictRendersEmptyServerValue(t *testing.T) {
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	oldValue := peopleValue(40, 0, definition, tuitest.TextValue("old server value"))
	currentValue := peopleValue(43, 0, definition, tuitest.TextValue(""))
	backend := &fakePeopleAttributesBackend{
		setAttributeErrs: []error{peoplebrowser.StaleValueError{CurrentValueID: 42}},
		attributePages: []*peoplebrowser.Attributes{{
			PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{
				Definition: definition, Current: []store.PersonAttributeValue{currentValue},
			}},
		}},
	}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
		Definition: definition, Current: []store.PersonAttributeValue{oldValue},
	})
	model.peopleState.attributeCursor = 1
	model, _ = sendKey(t, model, key('e'))
	model.peopleState.form.ValueInput.SetValue("preserved draft")

	model, submit := sendKey(t, model, keyEnter())
	stale := tuitest.CommandMessage[peopleAttributeSetMsg](t, submit)
	updated, reload := model.Update(stale)
	model = asModel(t, updated)
	loaded := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload)
	model = sendMsg(t, model, loaded)

	view := tuitest.StripANSI(model.peopleState.form.View(&model.styles))
	assert.Contains(t, view, "Server: \nDraft:  preserved draft")
	assert.Equal(t, "preserved draft", model.peopleState.form.Draft)
	assert.False(t, model.peopleState.form.StaleReloadPending)
}

func TestPeopleAttributeStaleReloadFailureKeepsWritesDisabledAndRetryable(t *testing.T) {
	assert := assert.New(t)
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	oldValue := peopleValue(40, 0, definition, tuitest.TextValue("old server value"))
	backend := &fakePeopleAttributesBackend{
		setAttributeErrs: []error{peoplebrowser.StaleValueError{CurrentValueID: 42}},
		attributeErrs: []error{
			errors.New("reload unavailable"), errors.New("reload still unavailable"),
		},
	}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
		Definition: definition, Current: []store.PersonAttributeValue{oldValue},
	})
	model.peopleState.attributeCursor = 1
	model, _ = sendKey(t, model, key('e'))
	model.peopleState.form.ValueInput.SetValue("preserved draft")

	model, submit := sendKey(t, model, keyEnter())
	stale := tuitest.CommandMessage[peopleAttributeSetMsg](t, submit)
	updated, firstReload := model.Update(stale)
	model = asModel(t, updated)

	model, blocked := sendKey(t, model, keyEnter())
	assert.Nil(blocked)
	assert.Len(backend.setRequests, 1)

	firstFailure := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, firstReload)
	model = sendMsg(t, model, firstFailure)
	assert.True(model.peopleState.form.StaleReloadPending)
	assert.Equal("preserved draft", model.peopleState.form.Draft)
	assert.Contains(model.peopleState.form.Notice, "reload failed")
	assert.Len(backend.setRequests, 1)

	model, retryReload := sendKey(t, model, keyEnter())
	secondFailure := tuitest.CommandMessage[peopleAttributesLoadedMsg](t, retryReload)
	assert.Equal([]int64{51, 51}, backend.attributeRequests)
	assert.Len(backend.setRequests, 1, "retry performs a read, never a write")
	model = sendMsg(t, model, secondFailure)
	assert.True(model.peopleState.form.StaleReloadPending)
	assert.Equal("preserved draft", model.peopleState.form.Draft)
	assert.Len(backend.setRequests, 1)
}

func TestPeopleAttributeStaleConflictDeletionCanBeExplicitlyRecreated(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	oldValue := peopleValue(40, 2, definition, tuitest.TextValue("old server value"))
	backend := &fakePeopleAttributesBackend{
		setAttributeErrs: []error{peoplebrowser.StaleValueError{CurrentValueID: 42}},
		attributePages:   []*peoplebrowser.Attributes{{PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{Definition: definition}}}},
	}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
		Definition: definition, Current: []store.PersonAttributeValue{oldValue},
	})
	model.peopleState.attributeCursor = 1
	model, _ = sendKey(t, model, key('e'))
	model.peopleState.form.ValueInput.SetValue("recreated draft")

	model, submit := sendKey(t, model, keyEnter())
	updated, reload := model.Update(tuitest.CommandMessage[peopleAttributeSetMsg](t, submit))
	model = asModel(t, updated)
	model = sendMsg(t, model, tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload))

	assert.False(model.peopleState.form.StaleReloadPending)
	assert.False(model.peopleState.form.ServerValuePresent)
	assert.Zero(model.peopleState.form.ExpectedValueID)
	assert.Equal("recreated draft", model.peopleState.form.Draft)
	assert.Contains(model.peopleState.form.Notice, "recreate")

	model, recreate := sendKey(t, model, keyEnter())
	_ = tuitest.CommandMessage[peopleAttributeSetMsg](t, recreate)
	require.Len(backend.setRequests, 2)
	assert.Nil(backend.setRequests[1].ExpectedValueID)
	require.NotNil(backend.setRequests[1].Ordinal)
	assert.Equal(int64(2), *backend.setRequests[1].Ordinal)
	assert.Equal("recreated draft", *backend.setRequests[1].Value.Text)
}

func TestPeopleLongTextEditorAcceptsNewlinesAndUsesControlSToSave(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	definition := tuitest.EditableDefinition(
		"notes", "Notes", store.AttributeValueText,
		store.AttributeFieldTextarea, store.AttributeCardinalitySingle,
	)
	backend := &fakePeopleAttributesBackend{}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{Definition: definition})
	model, _ = sendKey(t, model, keyEnter())

	for _, input := range []tea.KeyPressMsg{key('l'), key('i'), key('n'), key('e'), key('1')} {
		model, _ = sendKey(t, model, input)
	}
	model, cmd := sendKey(t, model, keyEnter())
	_ = cmd
	assert.Empty(backend.setRequests, "Enter inserts a newline instead of saving a textarea")
	assert.Equal("line1\n", model.peopleState.form.Draft)
	for _, input := range []tea.KeyPressMsg{key('l'), key('i'), key('n'), key('e'), key('2')} {
		model, _ = sendKey(t, model, input)
	}

	assert.Contains(tuitest.StripANSI(model.peopleState.form.View(&model.styles)), "Ctrl+S saves")
	_, save := sendKey(t, model, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	require.NotNil(save)
	_ = tuitest.CommandMessage[peopleAttributeSetMsg](t, save)
	require.Len(backend.setRequests, 1)
	assert.Equal("line1\nline2", *backend.setRequests[0].Value.Text)
}

func TestPeopleLongTextEditPreservesMultilineDraftAcrossStaleReload(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	definition := tuitest.EditableDefinition(
		"notes", "Notes", store.AttributeValueText,
		store.AttributeFieldTextarea, store.AttributeCardinalitySingle,
	)
	oldValue := peopleValue(40, 0, definition, tuitest.TextValue("old"))
	currentValue := peopleValue(43, 0, definition, tuitest.TextValue("server current"))
	backend := &fakePeopleAttributesBackend{
		setAttributeErrs: []error{peoplebrowser.StaleValueError{CurrentValueID: 42}},
		attributePages: []*peoplebrowser.Attributes{{
			PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{
				Definition: definition, Current: []store.PersonAttributeValue{currentValue},
			}},
		}},
	}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{
		Definition: definition, Current: []store.PersonAttributeValue{oldValue},
	})
	model.peopleState.attributeCursor = 1
	model, _ = sendKey(t, model, key('e'))
	model, _ = sendKey(t, model, keyEnter())
	model, _ = sendKey(t, model, key('x'))
	assert.Equal("old\nx", model.peopleState.form.Draft)

	model, save := sendKey(t, model, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	updated, reload := model.Update(tuitest.CommandMessage[peopleAttributeSetMsg](t, save))
	model = asModel(t, updated)
	model = sendMsg(t, model, tuitest.CommandMessage[peopleAttributesLoadedMsg](t, reload))
	assert.Equal("old\nx", model.peopleState.form.Draft)
	assert.Equal("old\nx", model.peopleState.form.ValueTextarea.Value())

	_, resubmit := sendKey(t, model, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	_ = tuitest.CommandMessage[peopleAttributeSetMsg](t, resubmit)
	require.Len(backend.setRequests, 2)
	assert.Equal("old\nx", *backend.setRequests[1].Value.Text)
	require.NotNil(backend.setRequests[1].ExpectedValueID)
	assert.Equal(int64(43), *backend.setRequests[1].ExpectedValueID)
}

func TestPeopleAttributesViewportKeepsSelectionVisible(t *testing.T) {
	assert := assert.New(t)
	groups := make([]peoplebrowser.AttributeGroup, 12)
	for i := range groups {
		groups[i] = peoplebrowser.AttributeGroup{Definition: tuitest.EditableDefinition(
			fmt.Sprintf("field-%d", i), fmt.Sprintf("Field %d", i),
			store.AttributeValueText, store.AttributeFieldText, store.AttributeCardinalitySingle,
		)}
	}
	model := peopleAttributesModel(&fakePeopleAttributesBackend{}, groups...)
	model.height = 10
	model.pageSize = 4

	model, _ = sendKey(t, model, key('G'))
	lines := model.peopleAttributesLines()
	assert.Positive(model.peopleState.attributeScrollOffset)
	assert.LessOrEqual(len(lines), model.peopleAttributesDataRows())
	assert.Contains(strings.Join(lines, "\n"), "▶  Field 11")
	assert.NotContains(strings.Join(lines, "\n"), "Field 0")

	model, _ = sendKey(t, model, keyHome())
	assert.Zero(model.peopleState.attributeScrollOffset)
	assert.Contains(strings.Join(model.peopleAttributesLines(), "\n"), "▶  Field 0")
}

func TestPeopleAttributeEscapeCancelsBeforeBackendMutation(t *testing.T) {
	assert := assert.New(t)
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	backend := &fakePeopleAttributesBackend{}
	model := peopleAttributesModel(backend, peoplebrowser.AttributeGroup{Definition: definition})
	model, _ = sendKey(t, model, keyEnter())
	model.peopleState.form.ValueInput.SetValue("unsaved")
	model.peopleState.form.Draft = "unsaved"
	model.modal = modalQuitConfirm

	model, cmd := sendKey(t, model, keyEsc())

	assert.Nil(cmd)
	model, cmd = sendKey(t, model, key('y'))

	assert.Nil(cmd)
	assert.Empty(backend.setRequests)
	assert.Equal(contactform.None, model.peopleState.form.Overlay)
	assert.Equal(modalQuitConfirm, model.modal, "People form must consume Esc before root modal")
}

func TestPeopleAttributeResponsesRejectStalePresentationRequestParticipantAndTab(t *testing.T) {
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText,
		store.AttributeFieldText, store.AttributeCardinalitySingle,
	)
	original := &peoplebrowser.Attributes{PersonID: 51}
	replacement := &peoplebrowser.Attributes{PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{
		Definition: definition,
	}}}
	model := peopleAttributesModel(&fakePeopleAttributesBackend{})
	model.peopleState.attributes = original
	model.peopleState.requestID = 5
	model.presentationGeneration = 9
	base := peopleAttributesLoadedMsg{
		attributes: replacement, participantID: 7, personID: 51,
		tab: peopleTabAttributes, requestID: 5, presentationGeneration: 9,
	}

	for _, mutate := range []func(*peopleAttributesLoadedMsg){
		func(msg *peopleAttributesLoadedMsg) { msg.presentationGeneration-- },
		func(msg *peopleAttributesLoadedMsg) { msg.requestID-- },
		func(msg *peopleAttributesLoadedMsg) { msg.participantID++ },
		func(msg *peopleAttributesLoadedMsg) { msg.tab = peopleTabOverview },
	} {
		msg := base
		mutate(&msg)
		model = sendMsg(t, model, msg)
		assert.Same(t, original, model.peopleState.attributes)
	}

	model.peopleState.tab = peopleTabOverview
	model = sendMsg(t, model, base)
	assert.Same(t, original, model.peopleState.attributes)
	assert.Equal(t, contactform.None, model.peopleState.form.Overlay)
}

func TestPeopleContactTabWaitsForContactLoad(t *testing.T) {
	model := peopleModel(&fakePeopleAttributesBackend{})
	model.mode = modePeople
	model.peopleState.level = peopleLevelContact
	model.peopleState.tab = peopleTabOverview
	model.peopleState.participantID = 7
	model.peopleState.contactLoading = true
	model.peopleState.requestID = 5

	model, cmd := sendKey(t, model, keyTab())

	assert.Nil(t, cmd)
	assert.Equal(t, peopleTabOverview, model.peopleState.tab)
	assert.Equal(t, uint64(5), model.peopleState.requestID)
}

func openPeopleAttributeForm(
	t *testing.T, backend *fakePeopleAttributesBackend, field store.AttributeFieldType, current string,
) Model {
	t.Helper()
	definition := tuitest.EditableDefinition(
		"nickname", "Nickname", store.AttributeValueText, field, store.AttributeCardinalitySingle,
	)
	group := peoplebrowser.AttributeGroup{Definition: definition}
	open := keyEnter()
	if current != "" {
		group.Current = []store.PersonAttributeValue{peopleValue(9, 0, definition, tuitest.TextValue(current))}
		open = key('e')
	}
	model := peopleAttributesModel(backend, group)
	if current != "" {
		model, _ = sendKey(t, model, keyDown())
	}
	model, _ = sendKey(t, model, open)
	require.Equal(t, contactform.AttributeValue, model.peopleState.form.Overlay)
	return model
}

func TestPeopleFormEscapeAsksBeforeDiscardingChanges(t *testing.T) {
	tests := []struct {
		name string
		open func(t *testing.T) Model
		edit tea.KeyPressMsg
	}{
		{name: "new field name", edit: key('x'), open: func(t *testing.T) Model {
			t.Helper()
			model, _ := sendKey(t, peopleAttributesModel(&fakePeopleAttributesBackend{}), key('n'))
			return model
		}},
		{name: "new field type", edit: keyRight(), open: func(t *testing.T) Model {
			t.Helper()
			model, _ := sendKey(t, peopleAttributesModel(&fakePeopleAttributesBackend{}), key('n'))
			model, _ = sendKey(t, model, keyTab())
			return model
		}},
		{name: "added value", edit: key('x'), open: func(t *testing.T) Model {
			t.Helper()
			return openPeopleAttributeForm(t, &fakePeopleAttributesBackend{}, store.AttributeFieldText, "")
		}},
		{name: "edited value", edit: key('x'), open: func(t *testing.T) Model {
			t.Helper()
			return openPeopleAttributeForm(t, &fakePeopleAttributesBackend{}, store.AttributeFieldText, "Al")
		}},
		{name: "edited long text", edit: key('x'), open: func(t *testing.T) Model {
			t.Helper()
			return openPeopleAttributeForm(t, &fakePeopleAttributesBackend{}, store.AttributeFieldTextarea, "one\n\ttwo")
		}},
		{name: "brief command", edit: key('x'), open: func(t *testing.T) Model {
			t.Helper()
			backend := &fakePeopleBriefBackend{fakePeopleBackend: &fakePeopleBackend{}}
			model, _ := sendKey(t, peopleBriefModel(backend, testPersonBrief()), key(':'))
			return model
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			untouched, _ := sendKey(t, test.open(t), keyEsc())
			assert.Equal(contactform.None, untouched.peopleState.form.Overlay, "an unchanged form closes at once")

			model := test.open(t)
			overlay := model.peopleState.form.Overlay
			model, _ = sendKey(t, model, test.edit)
			edited := tuitest.StripANSI(model.renderView())

			model, _ = sendKey(t, model, keyEsc())
			assert.Equal(overlay, model.peopleState.form.Overlay)
			assert.Contains(tuitest.StripANSI(model.renderView()), "Discard unsaved changes?")

			model, cmd := sendKey(t, model, keyEnter())
			assert.Nil(cmd, "only y discards")
			assert.Contains(tuitest.StripANSI(model.renderView()), "Discard unsaved changes?")

			model, _ = sendKey(t, model, keyEsc())
			assert.Equal(edited, tuitest.StripANSI(model.renderView()), "Esc returns to the edited form")

			model, _ = sendKey(t, model, keyEsc())
			model, _ = sendKey(t, model, key('n'))
			assert.Equal(edited, tuitest.StripANSI(model.renderView()), "n returns to the edited form")

			model, _ = sendKey(t, model, keyEsc())
			model, _ = sendKey(t, model, key('y'))
			assert.Equal(contactform.None, model.peopleState.form.Overlay)
		})
	}
}

func TestPeopleFormEscapeWaitsForPendingSave(t *testing.T) {
	t.Run("value", func(t *testing.T) {
		assert := assert.New(t)
		model := openPeopleAttributeForm(t, &fakePeopleAttributesBackend{}, store.AttributeFieldText, "")
		model, _ = sendKey(t, model, key('x'))
		model, save := sendKey(t, model, keyEnter())
		saved := tuitest.CommandMessage[peopleAttributeSetMsg](t, save)

		model, _ = sendKey(t, model, keyEsc())
		assert.Equal(contactform.AttributeValue, model.peopleState.form.Overlay)
		view := tuitest.StripANSI(model.renderView())
		assert.Contains(view, "Saving value...")
		assert.NotContains(view, "Esc cancels")

		model = sendMsg(t, model, saved)
		assert.Equal(contactform.None, model.peopleState.form.Overlay)
		assert.Contains(model.peopleState.attributesNotice, "Value saved")
	})

	t.Run("new field", func(t *testing.T) {
		assert := assert.New(t)
		definition := tuitest.EditableDefinition(
			"nickname", "Nickname", store.AttributeValueText,
			store.AttributeFieldText, store.AttributeCardinalitySingle,
		)
		model := peopleAttributesModel(&fakePeopleAttributesBackend{createdDefinition: &definition})
		model, _ = sendKey(t, model, key('n'))
		model, _ = sendKey(t, model, key('x'))
		for range 3 {
			model, _ = sendKey(t, model, keyTab())
		}
		model, save := sendKey(t, model, keyEnter())
		created := tuitest.CommandMessage[peopleFieldCreatedMsg](t, save)

		model, _ = sendKey(t, model, keyEsc())
		assert.Equal(contactform.NewField, model.peopleState.form.Overlay)
		view := tuitest.StripANSI(model.renderView())
		assert.Contains(view, "Saving field...")
		assert.NotContains(view, "Esc cancels")

		model = sendMsg(t, model, created)
		assert.Equal(contactform.AttributeValue, model.peopleState.form.Overlay)
	})
}

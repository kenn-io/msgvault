package tuitest

import "go.kenn.io/msgvault/internal/store"

func EditableDefinition(
	slug, label string, valueType store.AttributeValueType,
	fieldType store.AttributeFieldType, cardinality store.AttributeCardinality,
) store.AttributeDefinition {
	return store.AttributeDefinition{
		ID: 9, ObjectType: store.AttributeObjectPerson, Slug: slug, Label: label,
		ValueType: valueType, FieldType: fieldType, Cardinality: cardinality,
		Ownership: store.AttributeOwnershipUser, UIEditable: true, APIMutable: true,
		IsActive: true,
	}
}

func TextValue(value string) store.AttributeValue {
	return store.AttributeValue{Type: store.AttributeValueText, Text: &value}
}

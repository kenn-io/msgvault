package daemonclient

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/peoplebrowser"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var _ peoplebrowser.SemanticPeopleSearcher = (*PeopleBrowser)(nil)
var _ peoplebrowser.OrganizationLister = (*PeopleBrowser)(nil)

func (b *PeopleBrowser) SearchSemanticPeople(ctx context.Context, request peoplebrowser.SemanticPeopleRequest) (*peoplebrowser.SemanticPeoplePage, error) {
	body := generated.SearchPeopleBody{Query: request.Query, Limit: new(int64(request.Limit))}
	if request.OrganizationID != 0 {
		body.OrganizationID = &request.OrganizationID
	}
	response, err := APIResponse(b.engine.store, func(client *apiclient.Client) (*generated.SearchPeopleResp, error) {
		return client.SearchPeopleWithResponse(ctx, &generated.SearchPeopleRequestOptions{Body: &body})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("empty semantic people response")
	}
	page := &peoplebrowser.SemanticPeoplePage{Results: make([]peoplebrowser.SemanticPersonMatch, 0, len(response.JSON200.Results))}
	for _, result := range response.JSON200.Results {
		page.Results = append(page.Results, peoplebrowser.SemanticPersonMatch{PersonID: result.Person.ID, DisplayName: result.Person.DisplayName, VCardUID: result.Person.VcardUID, Score: result.Score})
	}
	return page, nil
}

func (b *PeopleBrowser) ListOrganizations(ctx context.Context, query string, limit, offset int) (*peoplebrowser.OrganizationPage, error) {
	response, err := APIResponse(b.engine.store, func(client *apiclient.Client) (*generated.ListOrganizationsResp, error) {
		return client.ListOrganizationsWithResponse(ctx, &generated.ListOrganizationsRequestOptions{Query: &generated.ListOrganizationsQuery{
			Q: optionalString(query), Limit: new(int64(limit)), Offset: new(int64(offset)),
		}})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("empty organization response")
	}
	data := response.JSON200
	page := &peoplebrowser.OrganizationPage{Organizations: make([]peoplebrowser.OrganizationSummary, 0, len(data.Organizations)), Total: data.Total, Limit: int(data.Limit), Offset: int(data.Offset)}
	for _, organization := range data.Organizations {
		page.Organizations = append(page.Organizations, peoplebrowser.OrganizationSummary{ID: organization.ID, Name: organization.Name})
	}
	page.HasMore = len(page.Organizations) > 0 && int64(page.Offset)+int64(len(page.Organizations)) < page.Total
	return page, nil
}

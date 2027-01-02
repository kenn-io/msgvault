package taskclient

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	kata "go.kenn.io/kata/pkg/client/generated"
	"golang.org/x/mod/semver"
)

const minKataAPISchemaVersion = "0.21.0"

// KataClient speaks Kata's native issue API. Its transport shares the generic
// client's endpoint validation, authentication, timeouts, and response limits.
type KataClient struct {
	transport *Client
	project   string
	projectID int64
}

// writeActor names msgvault on every write. Kata attributes the write to the
// credential's own actor when it has one; a static token has none, and Kata
// rejects attributed writes that name no actor.
const writeActor = "msgvault"

type KataTask struct {
	UID           string
	Ref           string
	QualifiedRef  string
	Project       string
	Title         string
	Body          string
	CommentBodies []string
	Revision      string
	Status        string
	Owner         string
	WebURL        string
	PriorityValue *int64
	Labels        []string
	Metadata      map[string]any
}

type KataCreate struct {
	Title, Body   string
	PriorityValue *int64
	Labels        []string
	Metadata      map[string]any
}

func NewKata(options ClientOptions) (*KataClient, error) {
	transport, err := newClient(options, false)
	if err != nil {
		return nil, err
	}
	return &KataClient{transport: transport}, nil
}

// ConnectKata discovers a local endpoint when none is configured and checks the native API and project.
func ConnectKata(ctx context.Context, cfg IntegrationConfig) (*KataClient, error) {
	if !cfg.Enabled {
		return nil, ErrNotFound
	}
	local := strings.TrimSpace(cfg.Endpoint) == ""
	if local {
		endpoint, err := DiscoverLocalKata(ctx)
		if err != nil {
			return nil, err
		}
		cfg.Endpoint = endpoint
	}
	transport, err := newClient(ClientOptions{Endpoint: cfg.Endpoint, APIKey: cfg.APIKey,
		TrustPrivateNetwork: cfg.TrustPrivateNetwork,
		Timeout:             cfg.Timeout, MaxResponseBytes: cfg.MaxResponseBytes, HTTPClient: cfg.HTTPClient}, !local)
	if err != nil {
		return nil, err
	}
	transport.allowUnknownMembers = true
	client := &KataClient{transport: transport}
	if err := client.checkSchema(ctx); err != nil {
		return nil, err
	}
	project := strings.TrimSpace(cfg.DefaultProject)
	id, err := client.resolveProject(ctx, project)
	if local && project == "msgvault" && errors.Is(err, ErrWrongProject) {
		request := kata.InitProjectRequestBody{Name: &project, Actor: new(writeActor)}
		var response kata.InitProjectResponseBody
		createErr := client.transport.doJSON(ctx, http.MethodPost, "/api/v1/projects", request, nil, &response, http.StatusOK, http.StatusCreated)
		id, err = client.resolveProject(ctx, project)
		if errors.Is(err, ErrWrongProject) && createErr != nil && !errors.Is(createErr, ErrConflict) {
			return nil, createErr
		}
	}
	if err != nil {
		return nil, err
	}
	client.project, client.projectID = project, id
	return client, nil
}

func EvaluateKata(ctx context.Context, cfg IntegrationConfig) Status {
	project := strings.TrimSpace(cfg.DefaultProject)
	if !cfg.Enabled {
		return status(StateDisabled, project, "Kata integration is disabled.")
	}
	client, err := ConnectKata(ctx, cfg)
	if err != nil {
		if errors.Is(err, ErrWrongProject) {
			return status(StateWrongProject, project, "The configured Kata project is empty or unavailable.")
		}
		return statusForError(err, project)
	}
	return withClientSecurityNote(status(StateReady, project, "Kata integration is ready."), client.transport)
}

func (c *KataClient) checkSchema(ctx context.Context) error {
	var health kata.HealthResponseBody
	if err := c.transport.doJSON(ctx, http.MethodGet, "/api/v1/health", nil, nil, &health, http.StatusOK); err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrIncompatible
		}
		return err
	}
	if health.APISchemaVersion == nil || !compatibleKataAPISchema(*health.APISchemaVersion) {
		return ErrIncompatible
	}
	return nil
}

func compatibleKataAPISchema(reported string) bool {
	version := "v" + strings.TrimPrefix(strings.TrimSpace(reported), "v")
	return semver.IsValid(version) && semver.Compare(version, "v"+minKataAPISchemaVersion) >= 0
}

func (c *KataClient) resolveProject(ctx context.Context, name string) (int64, error) {
	if name == "" {
		return 0, ErrWrongProject
	}
	if name == c.project {
		return c.projectID, nil
	}
	projects, err := c.listProjects(ctx)
	if err != nil {
		return 0, err
	}
	for _, project := range projects {
		if project.Name == name && project.Active && project.DeletedAt == nil {
			return project.ID, nil
		}
	}
	return 0, ErrWrongProject
}

func (c *KataClient) resolveProjectName(ctx context.Context, id int64, uid string) (string, bool, error) {
	if id != 0 && id == c.projectID && c.project != "" {
		return c.project, true, nil
	}
	projects, err := c.listProjects(ctx)
	if err != nil {
		return "", false, err
	}
	for _, project := range projects {
		if (id != 0 && project.ID == id) || (uid != "" && project.UID == uid) {
			if project.Name != "" {
				return project.Name, true, nil
			}
		}
	}
	return "", false, nil
}

func (c *KataClient) listProjects(ctx context.Context) ([]kata.ProjectOut, error) {
	transport := *c.transport
	transport.maxResponseBytes = max(transport.maxResponseBytes, issueListMaxResponseBytes)
	var response kata.ListProjectsResponseBody
	if err := transport.doJSON(ctx, http.MethodGet, "/api/v1/projects", nil, nil, &response, http.StatusOK); err != nil {
		return nil, err
	}
	return response.Projects, nil
}

func (c *KataClient) issuePath(ctx context.Context, project, suffix string) (string, error) {
	id, err := c.resolveProject(ctx, project)
	if err != nil {
		return "", err
	}
	return "/api/v1/projects/" + strconv.FormatInt(id, 10) + "/issues" + suffix, nil
}

// issueListMaxResponseBytes bounds an issue list, which Kata returns
// as whole issues. An issue msgvault files stays under 800 KiB even with every
// quoted rune escaped, so this reads at least 20 of the largest, and a bigger
// reply fails as too large instead of growing without limit.
const issueListMaxResponseBytes = 16 << 20

// ListPersonTasks filters before Kata serializes issues, so unrelated tasks do
// not consume the bounded response. The caller requests one extra to detect truncation.
func (c *KataClient) ListPersonTasks(ctx context.Context, project, personUID string, limit int) ([]KataTask, error) {
	if strings.TrimSpace(personUID) == "" || limit < 1 || limit > 101 {
		return nil, ErrRequestRejected
	}
	query := url.Values{"meta": {"msgvault.person=" + personUID}, "status": {"open"}, "limit": {strconv.Itoa(limit)}}
	tasks, _, err := c.listProjectIssues(ctx, project, query)
	return tasks, err
}

// OpenIssues lists the project's most recently updated open issues. Every
// Kata API msgvault accepts orders an unsorted list this way, while
// sort=created needs a newer one. One extra issue detects a missing truncated flag.
func (c *KataClient) OpenIssues(ctx context.Context, project string, limit int) ([]KataTask, bool, error) {
	issues, truncated, err := c.listProjectIssues(ctx, project, url.Values{"status": {"open"}, "limit": {strconv.Itoa(limit + 1)}})
	if len(issues) > limit {
		return issues[:limit], true, err
	}
	return issues, truncated, err
}

// SearchOpenIssues searches open issue text and matches exact qualified refs.
func (c *KataClient) SearchOpenIssues(ctx context.Context, project, query string, limit int) ([]KataTask, bool, error) {
	var exact *KataTask
	if name, ref, ok := strings.Cut(query, "#"); ok && name == project && ref != "" && !strings.ContainsAny(name+ref, " \t\r\n#") {
		issue, err := c.GetTask(ctx, project, ref)
		if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrInvalidRef) {
			return nil, false, err
		}
		if err == nil && issue.Project == project {
			exact = &issue
		}
	}
	id, err := c.resolveProject(ctx, project)
	if err != nil {
		return nil, false, err
	}
	values := url.Values{"q": {query}, "status": {"open"}, "mode": {"lexical"}, "limit": {strconv.Itoa(limit + 1)}}
	path := "/api/v1/projects/" + strconv.FormatInt(id, 10) + "/search?" + values.Encode()
	transport := *c.transport
	transport.maxResponseBytes = max(transport.maxResponseBytes, issueListMaxResponseBytes)
	var response kata.SearchResponseBody
	if err := transport.doJSON(ctx, http.MethodGet, path, nil, nil, &response, http.StatusOK); err != nil {
		return nil, false, err
	}
	tasks := make([]KataTask, 0, len(response.Results))
	if exact != nil {
		tasks = append(tasks, *exact)
	}
	for _, hit := range response.Results {
		issue := hit.Issue
		if exact != nil && issue.UID == exact.UID {
			continue
		}
		tasks = append(tasks, taskFromKataIssue(project, kata.ShowIssueOut{UID: issue.UID, ShortID: issue.ShortID, Title: issue.Title, Body: issue.Body, Revision: issue.Revision, Metadata: issue.Metadata, Status: issue.Status, Priority: issue.Priority, Owner: issue.Owner}, nil, hit.WebURL))
	}
	truncated := len(tasks) > limit
	if truncated {
		tasks = tasks[:limit]
	}
	return tasks, truncated, nil
}

func (c *KataClient) listProjectIssues(ctx context.Context, project string, query url.Values) ([]KataTask, bool, error) {
	path, err := c.issuePath(ctx, project, "?"+query.Encode())
	if err != nil {
		return nil, false, err
	}
	transport := *c.transport
	transport.maxResponseBytes = max(transport.maxResponseBytes, issueListMaxResponseBytes)
	var response kata.ListIssuesResponseBody
	if err := transport.doJSON(ctx, http.MethodGet, path, nil, nil, &response, http.StatusOK); err != nil {
		return nil, false, err
	}
	result := make([]KataTask, 0, len(response.Issues))
	for _, issue := range response.Issues {
		task := taskFromKataIssue(project, kata.ShowIssueOut{UID: issue.UID, ShortID: issue.ShortID, Title: issue.Title, Body: issue.Body, Revision: issue.Revision, Metadata: issue.Metadata, Status: issue.Status, Priority: issue.Priority, Owner: issue.Owner}, issue.Labels, issue.WebURL)
		task.QualifiedRef = issue.QualifiedID
		result = append(result, task)
	}
	return result, response.Truncated, nil
}

func (c *KataClient) CreateTask(ctx context.Context, project, idempotencyKey string, create KataCreate) (KataTask, error) {
	task, _, err := c.CreateTaskReused(ctx, project, idempotencyKey, create)
	return task, err
}

// CreateTaskReused also reports whether Kata answered with the issue an
// earlier request under the same key created.
func (c *KataClient) CreateTaskReused(ctx context.Context, project, idempotencyKey string, create KataCreate) (KataTask, bool, error) {
	if strings.TrimSpace(idempotencyKey) == "" {
		return KataTask{}, false, ErrIdempotencyKeyRequired
	}
	if strings.TrimSpace(create.Title) == "" {
		return KataTask{}, false, fmt.Errorf("%w: task title is required", ErrRequestRejected)
	}
	if create.PriorityValue != nil && (*create.PriorityValue < 0 || *create.PriorityValue > 4) {
		return KataTask{}, false, fmt.Errorf("%w: unsupported priority", ErrRequestRejected)
	}
	path, err := c.issuePath(ctx, project, "")
	if err != nil {
		return KataTask{}, false, err
	}
	// Different people can need identical todos. The retry key still prevents
	// duplicate creation when the same request is sent again.
	request := kata.CreateIssueRequestBody{Actor: new(writeActor), Title: create.Title, Body: &create.Body, Labels: create.Labels, Metadata: create.Metadata, Priority: create.PriorityValue, ForceNew: new(true)}
	var response kata.MutationResponseBody
	if err := c.transport.doJSON(ctx, http.MethodPost, path, request, http.Header{"Idempotency-Key": {idempotencyKey}}, &response, http.StatusOK); err != nil {
		return KataTask{}, false, err
	}
	task, err := c.GetTask(ctx, project, response.Issue.UID)
	return task, response.Reused != nil && *response.Reused, err
}

func (c *KataClient) GetTask(ctx context.Context, project, taskID string) (KataTask, error) {
	if err := validatePathSegment(taskID); err != nil {
		return KataTask{}, fmt.Errorf("%w: invalid path identity", ErrInvalidRef)
	}
	requestedID, err := c.resolveProject(ctx, project)
	if err != nil {
		return KataTask{}, err
	}
	path := "/api/v1/projects/" + strconv.FormatInt(requestedID, 10) + "/issues/" + taskID
	var response kata.ShowIssueResponseBody
	if err := c.transport.doJSON(ctx, http.MethodGet, path, nil, nil, &response, http.StatusOK); err != nil {
		return KataTask{}, err
	}
	actualProject := project
	if response.Issue.ProjectID != 0 && response.Issue.ProjectID != requestedID {
		projectUID := ""
		if response.Issue.ProjectUID != nil {
			projectUID = *response.Issue.ProjectUID
		}
		resolved, found, err := c.resolveProjectName(ctx, response.Issue.ProjectID, projectUID)
		if err != nil {
			return KataTask{}, err
		}
		if found {
			actualProject = resolved
		} else {
			actualProject = ""
		}
	}
	labels := make([]string, 0, len(response.Labels))
	for _, label := range response.Labels {
		labels = append(labels, label.Label)
	}
	task := taskFromKataIssue(actualProject, response.Issue, labels, response.WebURL)
	for _, comment := range response.Comments {
		task.CommentBodies = append(task.CommentBodies, comment.Body)
	}
	return task, nil
}

// MutateMetadata binds compound edits to the revision read by the caller.
func (c *KataClient) MutateMetadata(ctx context.Context, project, taskID, revision string, patch map[string]any) (KataTask, error) {
	if strings.TrimSpace(revision) == "" {
		return KataTask{}, ErrRevisionRequired
	}
	number, err := strconv.ParseInt(revision, 10, 64)
	if err != nil || number < 0 {
		return KataTask{}, ErrInvalidResponse
	}
	return c.patchMetadata(ctx, project, taskID, kata.PatchIssueMetadataRequestBody{Actor: new(writeActor), Patch: patch}, http.Header{"If-Match": {fmt.Sprintf(`"rev-%d"`, number)}})
}

// MutateMetadataKey guards just the changed key, preserving unrelated concurrent
// edits. A nil previous value requires the key to be absent.
func (c *KataClient) MutateMetadataKey(ctx context.Context, project, taskID, key string, previous, value any) (KataTask, error) {
	guard := &kata.MetadataPatchGuard_OneOf{}
	if previous == nil {
		guard.N, guard.B = 2, kata.MetadataPatchGuard_OneOf_1{Key: key, IfAbsent: kata.True}
	} else {
		encoded, err := json.Marshal(previous)
		if err != nil {
			return KataTask{}, fmt.Errorf("encode metadata guard: %w", err)
		}
		guard.N, guard.A = 1, kata.MetadataPatchGuard_OneOf_0{Key: key, IfValue: string(encoded)}
	}
	return c.patchMetadata(ctx, project, taskID, kata.PatchIssueMetadataRequestBody{Actor: new(writeActor), Patch: map[string]any{key: value}, Guard: &kata.MetadataPatchGuard{MetadataPatchGuard_OneOf: guard}}, nil)
}

func (c *KataClient) patchMetadata(ctx context.Context, project, taskID string, request kata.PatchIssueMetadataRequestBody, headers http.Header) (KataTask, error) {
	if err := validatePathSegment(taskID); err != nil {
		return KataTask{}, fmt.Errorf("%w: invalid path identity", ErrInvalidRef)
	}
	path, err := c.issuePath(ctx, project, "/"+taskID+"/metadata")
	if err != nil {
		return KataTask{}, err
	}
	var response kata.PatchIssueMetadataResponseBody
	if err := c.transport.doJSON(ctx, http.MethodPost, path, request, headers, &response, http.StatusOK); err != nil {
		return KataTask{}, err
	}
	return c.GetTask(ctx, project, response.Issue.UID)
}

func taskFromKataIssue(project string, issue kata.ShowIssueOut, labels []string, webURL *string) KataTask {
	qualifiedRef := ""
	if project != "" && issue.ShortID != "" {
		qualifiedRef = project + "#" + issue.ShortID
	}
	task := KataTask{UID: issue.UID, Ref: issue.ShortID, QualifiedRef: qualifiedRef, Project: project, Title: issue.Title, Body: issue.Body, Revision: strconv.FormatInt(issue.Revision, 10), Metadata: issue.Metadata, Status: issue.Status, PriorityValue: issue.Priority, Labels: labels}
	if issue.Owner != nil {
		task.Owner = *issue.Owner
	}
	if webURL != nil {
		task.WebURL = *webURL
	}
	return task
}

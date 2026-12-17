package github

import (
	"maps"
	"net/http"
	"testing"

	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// testResourceConfig builds a configuration for r from attrs, with every
// other attribute of the resource left null.
func testResourceConfig(t *testing.T, r *schema.Resource, attrs map[string]cty.Value) *terraform.ResourceConfig {
	t.Helper()

	block := r.CoreConfigSchema()
	vals := make(map[string]cty.Value)
	for name, ty := range block.ImpliedType().AttributeTypes() {
		if v, ok := attrs[name]; ok {
			vals[name] = v
			continue
		}
		vals[name] = cty.NullVal(ty)
	}

	return terraform.NewResourceConfigShimmed(cty.ObjectVal(vals), block)
}

// repositoryMoveTestResource describes a resource that uses diffRepositoryMove
// for the shared tests of the plan-time diff and of the update that moves it.
type repositoryMoveTestResource struct {
	name string
	res  func() *schema.Resource
	// state holds the prior state attributes besides id, repository and
	// repository_id, for a resource in "old-repo" (repository ID 42).
	state map[string]string
	// config holds the configuration attributes besides repository.
	config map[string]cty.Value
	// computed lists the computed attributes the resource passes to
	// diffRepositoryMove, which a move plans as unknown.
	computed []string
	// id returns the resource ID in repo: with moved unset, the ID in the
	// prior state or after a rename; with moved set, the ID after a move,
	// which may come from the create response.
	id func(repo string, moved bool) string
	// The functions below return the mock API requests and responses of one
	// step of TestRepositoryMoveUpdate in repo, in the order the resource
	// makes them. update is the in-place update of a rename, including any
	// read after it; create is the create of a move, which may make other
	// requests first (such as fetching a public key) that always succeed,
	// and whose request that creates the object answers with status; read is
	// the read after a move; remove is the delete from the old repository,
	// whose request that deletes the object answers with status. On an
	// error status, create and remove return no requests after the failing
	// one, because the resource stops there. Every field is set. For a
	// resource that deletes nothing, remove returns no requests, and the
	// cases that answer the delete with an error are skipped for it. On a
	// 2xx status the entry answers with its own body, such as a create
	// response that carries the new object's ID; on another status it
	// answers with errBody.
	update func(repo string) []*mockResponse
	create func(repo string, status int, errBody string) []*mockResponse
	read   func(repo string) []*mockResponse
	remove func(repo string, status int, errBody string) []*mockResponse
	// afterUpdate holds the state attributes expected after a successful
	// rename or move, besides id, repository and repository_id.
	afterUpdate map[string]string
}

// actionsVariableMoveBody is the variable the mock API returns after a
// rename or a move, with the timestamps in actionsVariableAfterMove.
const actionsVariableMoveBody = `{"name": "TEST", "value": "my-value", "created_at": "2026-02-01T00:00:00Z", "updated_at": "2026-02-01T00:00:00Z"}`

var actionsVariableAfterMove = map[string]string{
	"created_at": "2026-02-01 00:00:00 +0000 UTC",
	"updated_at": "2026-02-01 00:00:00 +0000 UTC",
}

// actionsVariableMoveSteps returns a step of one request to path in a
// repository, answered with status and body, followed by the read of the
// variable when the request is the update.
func actionsVariableMoveSteps(method, path string, status int, body string) func(repo string) []*mockResponse {
	return func(repo string) []*mockResponse {
		step := &mockResponse{ExpectedUri: "/repos/owner/" + repo + path, ExpectedMethod: method, StatusCode: status, ResponseBody: body}
		if method == "PATCH" {
			step.ExpectedBody = []byte(`{"name":"TEST","value":"my-value"}`)
		}
		steps := []*mockResponse{step}
		if method == "PATCH" {
			steps = append(steps, &mockResponse{ExpectedUri: "/repos/owner/" + repo + path, ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: actionsVariableMoveBody})
		}
		return steps
	}
}

// actionsVariableCreateSteps returns the create step of a variable in the
// collection at path, which must send the variable's name and value. GitHub
// answers a successful create with no body.
func actionsVariableCreateSteps(path string) func(repo string, status int, errBody string) []*mockResponse {
	return func(repo string, status int, errBody string) []*mockResponse {
		return []*mockResponse{{
			ExpectedUri:    "/repos/owner/" + repo + path,
			ExpectedMethod: "POST",
			ExpectedBody:   []byte(`{"name":"TEST","value":"my-value"}`),
			StatusCode:     status,
			ResponseBody:   errorBodyFor(status, errBody),
		}}
	}
}

// actionsVariableRemoveSteps returns the delete step of the variable at path.
// GitHub answers a successful delete with no body.
func actionsVariableRemoveSteps(path string) func(repo string, status int, errBody string) []*mockResponse {
	return func(repo string, status int, errBody string) []*mockResponse {
		return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + path, ExpectedMethod: "DELETE", StatusCode: status, ResponseBody: errorBodyFor(status, errBody)}}
	}
}

// errorBodyFor returns errBody for a status outside 2xx and an empty body
// otherwise, for a step whose success response has no body.
func errorBodyFor(status int, errBody string) string {
	if status >= 200 && status < 300 {
		return ""
	}
	return errBody
}

// repositoryMoveTestResources lists every resource that uses
// diffRepositoryMove.
var repositoryMoveTestResources = []repositoryMoveTestResource{
	{
		name: "github_actions_variable",
		res:  resourceGithubActionsVariable,
		state: map[string]string{
			"variable_name": "TEST",
			"value":         "my-value",
			"created_at":    "2026-01-01 00:00:00 +0000 UTC",
			"updated_at":    "2026-01-01 00:00:00 +0000 UTC",
		},
		config: map[string]cty.Value{
			"variable_name": cty.StringVal("TEST"),
			"value":         cty.StringVal("my-value"),
		},
		computed:    []string{"created_at", "updated_at"},
		id:          func(repo string, _ bool) string { return repo + ":TEST" },
		update:      actionsVariableMoveSteps("PATCH", "/actions/variables/TEST", http.StatusNoContent, ""),
		create:      actionsVariableCreateSteps("/actions/variables"),
		read:        actionsVariableMoveSteps("GET", "/actions/variables/TEST", http.StatusOK, actionsVariableMoveBody),
		remove:      actionsVariableRemoveSteps("/actions/variables/TEST"),
		afterUpdate: actionsVariableAfterMove,
	},
	{
		name: "github_actions_environment_variable",
		res:  resourceGithubActionsEnvironmentVariable,
		state: map[string]string{
			"environment":   "prod",
			"variable_name": "TEST",
			"value":         "my-value",
			"created_at":    "2026-01-01 00:00:00 +0000 UTC",
			"updated_at":    "2026-01-01 00:00:00 +0000 UTC",
		},
		config: map[string]cty.Value{
			"environment":   cty.StringVal("prod"),
			"variable_name": cty.StringVal("TEST"),
			"value":         cty.StringVal("my-value"),
		},
		computed:    []string{"created_at", "updated_at"},
		id:          func(repo string, _ bool) string { return repo + ":prod:TEST" },
		update:      actionsVariableMoveSteps("PATCH", "/environments/prod/variables/TEST", http.StatusNoContent, ""),
		create:      actionsVariableCreateSteps("/environments/prod/variables"),
		read:        actionsVariableMoveSteps("GET", "/environments/prod/variables/TEST", http.StatusOK, actionsVariableMoveBody),
		remove:      actionsVariableRemoveSteps("/environments/prod/variables/TEST"),
		afterUpdate: actionsVariableAfterMove,
	},
}

// stateIn returns the prior state of rt in "old-repo" with the given
// repository_id ("" leaves it out).
func (rt repositoryMoveTestResource) stateIn(repositoryID string) *terraform.InstanceState {
	attrs := map[string]string{
		"id":         rt.id("old-repo", false),
		"repository": "old-repo",
	}
	if repositoryID != "" {
		attrs["repository_id"] = repositoryID
	}
	maps.Copy(attrs, rt.state)

	return &terraform.InstanceState{ID: attrs["id"], Attributes: attrs}
}

// configIn returns the configuration of rt in repository.
func (rt repositoryMoveTestResource) configIn(t *testing.T, repository cty.Value) *terraform.ResourceConfig {
	t.Helper()

	attrs := map[string]cty.Value{"repository": repository}
	maps.Copy(attrs, rt.config)

	return testResourceConfig(t, rt.res(), attrs)
}

// TestDiffRepositoryMove runs the plan-time diff of every resource that uses
// diffRepositoryMove after its repository argument changed from "old-repo"
// (repository ID 42) to another value. A change of repository must never
// replace the resource, because the plan Terraform repeats during apply must
// take the same action, and a repository that cannot be read at plan time can
// exist with another ID by then. Only a repository found with the stored ID (a
// rename) keeps repository_id and the computed attributes known.
func TestDiffRepositoryMove(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		repository   cty.Value
		repositoryID string
		responses    []*mockResponse
		wantComputed bool
		wantErr      bool
	}{
		{
			name:         "renamed_repository_keeps_values_known",
			repository:   cty.StringVal("new-repo"),
			repositoryID: "42",
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 200, ResponseBody: `{"id": 42, "name": "new-repo"}`},
			},
			wantComputed: false,
		},
		{
			name:         "other_repository_marks_values_unknown",
			repository:   cty.StringVal("new-repo"),
			repositoryID: "42",
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 200, ResponseBody: `{"id": 43, "name": "new-repo"}`},
			},
			wantComputed: true,
		},
		{
			name:         "repository_not_found_marks_values_unknown",
			repository:   cty.StringVal("new-repo"),
			repositoryID: "42",
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 404, ResponseBody: `{"message": "Not Found"}`},
			},
			wantComputed: true,
		},
		{
			name:         "unknown_repository_marks_values_unknown",
			repository:   cty.UnknownVal(cty.String),
			repositoryID: "42",
			wantComputed: true,
		},
		{
			name:         "missing_repository_id_marks_values_unknown",
			repository:   cty.StringVal("new-repo"),
			wantComputed: true,
		},
		{
			name:         "lookup_error_is_returned",
			repository:   cty.StringVal("new-repo"),
			repositoryID: "42",
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 403, ResponseBody: `{"message": "Forbidden"}`},
			},
			wantErr: true,
		},
	}

	for _, rt := range repositoryMoveTestResources {
		for _, tc := range cases {
			t.Run(rt.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				meta := newSequenceMockOwner(t, tc.responses)
				r := rt.res()

				diff, err := r.SimpleDiff(t.Context(), rt.stateIn(tc.repositoryID), rt.configIn(t, tc.repository), meta)
				if tc.wantErr {
					if err == nil {
						t.Fatal("expected an error, got none")
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				if diff.RequiresNew() {
					t.Errorf("diff requires a new resource, want an update: %v", diff.Attributes)
				}

				attr, ok := diff.Attributes["repository"]
				if !ok || attr == nil {
					t.Fatalf("expected a diff on repository, got %v", diff.Attributes)
				}
				if attr.RequiresNew {
					t.Error("repository RequiresNew = true, want false")
				}

				for _, k := range append([]string{"repository_id"}, rt.computed...) {
					got := false
					if a, ok := diff.Attributes[k]; ok && a != nil {
						got = a.NewComputed
					}
					if got != tc.wantComputed {
						t.Errorf("%s NewComputed = %t, want %t", k, got, tc.wantComputed)
					}
				}
			})
		}
	}
}

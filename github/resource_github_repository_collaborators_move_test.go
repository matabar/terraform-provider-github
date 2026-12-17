package github

import (
	"net/http"
	"testing"

	"github.com/hashicorp/go-cty/cty"
)

// collaboratorsMoveInvitation is the invitation GitHub returns when the user
// is invited to the repository a move targets.
const collaboratorsMoveInvitation = `{"id": 7, "invitee": {"login": "alice"}, "permissions": "write"}`

// collaboratorsMoveState returns the prior state attributes of a
// github_repository_collaborators resource that manages the user "alice" with
// push permission, in the flat form the SDK stores: the set hash of the user
// comes from the resource's own schema.
func collaboratorsMoveState() map[string]string {
	d := resourceGithubRepositoryCollaborators().TestResourceData()
	d.SetId("42")
	if err := d.Set("invitation_ids", map[string]any{}); err != nil {
		panic(err)
	}
	if err := d.Set("user", []any{map[string]any{"username": "alice", "permission": "push"}}); err != nil {
		panic(err)
	}
	if err := d.Set("owner_configured", false); err != nil {
		panic(err)
	}

	state := map[string]string{}
	for k, v := range d.State().Attributes {
		if k != "id" && k != "repository" && k != "repository_id" {
			state[k] = v
		}
	}
	return state
}

// collaboratorsListSteps returns the requests that read the collaborators and
// the invitations of repo, where alice is a direct collaborator when
// collaborator is set and has a pending invitation when invited is set.
func collaboratorsListSteps(repo string, collaborator, invited bool) []*mockResponse {
	direct, invitations := `[]`, `[]`
	if collaborator {
		direct = `[{"login": "alice", "role_name": "write"}]`
	}
	if invited {
		invitations = "[" + collaboratorsMoveInvitation + "]"
	}

	return []*mockResponse{
		{ExpectedUri: "/repos/owner/" + repo + "/collaborators?affiliation=direct", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: direct},
		{ExpectedUri: "/repos/owner/" + repo + "/collaborators?affiliation=outside", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `[]`},
		{ExpectedUri: "/repos/owner/" + repo + "/invitations", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: invitations},
	}
}

// collaboratorsMoveTestResource returns the entry of
// github_repository_collaborators for the shared repository move tests. A
// rename finds alice in the renamed repository and changes nothing. A move
// invites alice to the new repository, then removes her from the old one.
func collaboratorsMoveTestResource() repositoryMoveTestResource {
	return repositoryMoveTestResource{
		name:     "github_repository_collaborators",
		res:      resourceGithubRepositoryCollaborators,
		state:    collaboratorsMoveState(),
		config:   map[string]cty.Value{"user": cty.SetVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"username": cty.StringVal("alice"), "permission": cty.StringVal("push")})})},
		computed: []string{"invitation_ids"},
		id: func(_ string, moved bool) string {
			if moved {
				return "43"
			}
			return "42"
		},
		update: func(repo string) []*mockResponse { return collaboratorsListSteps(repo, true, false) },
		create: func(repo string, status int, errBody string) []*mockResponse {
			body := collaboratorsMoveInvitation
			if status < 200 || status >= 300 {
				body = errBody
			}
			return append(collaboratorsListSteps(repo, false, false), &mockResponse{
				ExpectedUri: "/repos/owner/" + repo + "/collaborators/alice", ExpectedMethod: "PUT",
				ExpectedBody: []byte(`{"permission":"push"}`), StatusCode: status, ResponseBody: body,
			})
		},
		// A move does not read the resource again.
		read: func(string) []*mockResponse { return nil },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			steps := collaboratorsListSteps(repo, true, false)
			if status == http.StatusNotFound {
				// The old repository is gone, so listing its collaborators fails.
				return []*mockResponse{{ExpectedUri: steps[0].ExpectedUri, ExpectedMethod: "GET", StatusCode: status, ResponseBody: errBody}}
			}
			return append(steps, &mockResponse{
				ExpectedUri: "/repos/owner/" + repo + "/collaborators/alice", ExpectedMethod: "DELETE",
				StatusCode: status, ResponseBody: errorBodyFor(status, errBody),
			})
		},
		afterUpdate: map[string]string{"user.#": "1"},
		afterMove:   map[string]string{"invitation_ids.%": "1", "invitation_ids.alice": "7"},
	}
}

// TestRepositoryCollaboratorsMoveTeams moves the teams of an organization
// repository: the move adds the team to the new repository, then removes it
// from the old one, after the same steps for users.
func TestRepositoryCollaboratorsMoveTeams(t *testing.T) {
	t.Parallel()

	userSteps := func(repo string) []*mockResponse { return collaboratorsListSteps(repo, false, false) }
	teams := func(repo, body string) *mockResponse {
		return &mockResponse{ExpectedUri: "/repos/owner/" + repo + "/teams", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: body}
	}
	teamRepo := func(repo, method string, status int) *mockResponse {
		return &mockResponse{ExpectedUri: "/orgs/owner/teams/core/repos/owner/" + repo, ExpectedMethod: method, StatusCode: status}
	}

	responses := []*mockResponse{
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
	}
	responses = append(responses, userSteps("new-repo")...)
	responses = append(responses, teams("new-repo", `[]`), teamRepo("new-repo", "PUT", http.StatusNoContent))
	responses = append(responses, userSteps("old-repo")...)
	responses = append(responses,
		teams("old-repo", `[{"id": 5, "slug": "core", "permission": "push", "access_source": "direct"}]`),
		teamRepo("old-repo", "DELETE", http.StatusNoContent),
	)

	meta := newSequenceMockOwner(t, responses)
	meta.IsOrganization = true
	meta.id = 1

	r := resourceGithubRepositoryCollaborators()
	d := r.TestResourceData()
	d.SetId("42")
	for k, v := range map[string]any{
		"repository":     "old-repo",
		"repository_id":  42,
		"team":           []any{map[string]any{"team_id": "core", "permission": "push"}},
		"invitation_ids": map[string]any{},
	} {
		if err := d.Set(k, v); err != nil {
			t.Fatalf("failed to build the state: %v", err)
		}
	}
	state := d.State()

	config := testResourceConfig(t, r, map[string]cty.Value{
		"repository": cty.StringVal("new-repo"),
		"team":       cty.SetVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{"team_id": cty.StringVal("core"), "permission": cty.StringVal("push")})}),
	})
	state.RawConfig = config.CtyValue

	diff, err := r.SimpleDiff(t.Context(), state, config, meta)
	if err != nil {
		t.Fatalf("unexpected plan error: %v", err)
	}
	if diff.RequiresNew() {
		t.Fatalf("plan requires a new resource, want an update: %v", diff.Attributes)
	}

	got, diags := r.Apply(t.Context(), state, diff, meta)
	if diags.HasError() {
		t.Fatalf("unexpected apply error: %v", diags)
	}
	if got.ID != "43" || got.Attributes["repository"] != "new-repo" || got.Attributes["repository_id"] != "43" {
		t.Errorf("state = id %q, repository %q, repository_id %q, want 43, new-repo, 43", got.ID, got.Attributes["repository"], got.Attributes["repository_id"])
	}
}

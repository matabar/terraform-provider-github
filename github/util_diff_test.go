package github

import (
	"maps"
	"testing"

	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// diffRepositoryTestConfig builds a configuration for r from attrs, with every
// other attribute of the resource left null.
func diffRepositoryTestConfig(t *testing.T, r *schema.Resource, attrs map[string]cty.Value) *terraform.ResourceConfig {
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

// TestDiffRepository runs the plan-time diff of every resource that uses
// diffRepository after its repository argument changed from "old-repo"
// (repository ID 42) to another value, and checks whether the plan replaces the
// resource. A plan must take the same action as the plan Terraform repeats
// during apply, so a repository that cannot be read yet (unknown, or not found
// because it is created in the same apply) must be replaced, and only a
// repository found with the same ID (a rename) may be updated in place.
func TestDiffRepository(t *testing.T) {
	t.Parallel()

	resources := []struct {
		name  string
		res   func() *schema.Resource
		attrs map[string]cty.Value
		// alwaysReplace is set where the schema marks repository ForceNew, so
		// every change replaces the resource, a rename too.
		alwaysReplace bool
	}{
		{name: "github_actions_environment_secret", res: resourceGithubActionsEnvironmentSecret},
		{name: "github_actions_environment_variable", res: resourceGithubActionsEnvironmentVariable},
		{name: "github_actions_secret", res: resourceGithubActionsSecret},
		{name: "github_actions_variable", res: resourceGithubActionsVariable},
		{name: "github_branch_default", res: resourceGithubBranchDefault},
		{name: "github_dependabot_secret", res: resourceGithubDependabotSecret},
		{name: "github_release", res: resourceGithubRelease},
		{name: "github_repository_collaborators", res: resourceGithubRepositoryCollaborators},
		{
			name: "github_repository_custom_property",
			res:  resourceGithubRepositoryCustomProperty,
			attrs: map[string]cty.Value{
				"property_type":  cty.StringVal("string"),
				"property_value": cty.SetVal([]cty.Value{cty.StringVal("value")}),
			},
		},
		{name: "github_repository_environment", res: resourceGithubRepositoryEnvironment},
		{name: "github_repository_environment_deployment_policy", res: resourceGithubRepositoryEnvironmentDeploymentPolicy},
		{name: "github_repository_file", res: resourceGithubRepositoryFile},
		{
			name:          "github_repository_pages",
			res:           resourceGithubRepositoryPages,
			attrs:         map[string]cty.Value{"build_type": cty.StringVal("workflow")},
			alwaysReplace: true,
		},
		{name: "github_repository_vulnerability_alerts", res: resourceGithubRepositoryVulnerabilityAlerts, alwaysReplace: true},
	}

	cases := []struct {
		name        string
		repository  cty.Value
		responses   []*mockResponse
		wantReplace bool
		wantErr     bool
	}{
		{
			name:       "renamed_repository_updates_in_place",
			repository: cty.StringVal("new-repo"),
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 200, ResponseBody: `{"id": 42, "name": "new-repo"}`},
			},
			wantReplace: false,
		},
		{
			name:       "other_repository_forces_replacement",
			repository: cty.StringVal("new-repo"),
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 200, ResponseBody: `{"id": 43, "name": "new-repo"}`},
			},
			wantReplace: true,
		},
		{
			name:       "repository_not_found_forces_replacement",
			repository: cty.StringVal("new-repo"),
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 404, ResponseBody: `{"message": "Not Found"}`},
			},
			wantReplace: true,
		},
		{
			name:        "unknown_repository_forces_replacement",
			repository:  cty.UnknownVal(cty.String),
			wantReplace: true,
		},
		{
			name:       "lookup_error_is_returned",
			repository: cty.StringVal("new-repo"),
			responses: []*mockResponse{
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: 403, ResponseBody: `{"message": "Forbidden"}`},
			},
			wantErr: true,
		},
	}

	for _, rt := range resources {
		for _, tc := range cases {
			t.Run(rt.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				ts := githubApiMock(tc.responses)
				defer ts.Close()

				meta := &Owner{name: "owner", v3client: mustCreateTestGitHubClient(t, ts.URL)}
				r := rt.res()

				state := &terraform.InstanceState{
					ID: "1",
					Attributes: map[string]string{
						"id":            "1",
						"repository":    "old-repo",
						"repository_id": "42",
					},
				}

				attrs := map[string]cty.Value{"repository": tc.repository}
				maps.Copy(attrs, rt.attrs)

				diff, err := r.SimpleDiff(t.Context(), state, diffRepositoryTestConfig(t, r, attrs), meta)
				if tc.wantErr {
					if err == nil {
						t.Fatal("expected an error, got none")
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				attr, ok := diff.Attributes["repository"]
				if !ok || attr == nil {
					t.Fatalf("expected a diff on repository, got %v", diff.Attributes)
				}
				wantReplace := tc.wantReplace || rt.alwaysReplace
				if attr.RequiresNew != wantReplace {
					t.Errorf("repository RequiresNew = %t, want %t", attr.RequiresNew, wantReplace)
				}
			})
		}
	}
}

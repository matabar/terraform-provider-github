package github

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/compare"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

func TestAccGithubActionsVariable(t *testing.T) {
	t.Parallel()

	skipUnauthenticated(t)

	t.Run("default", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)

		config := fmt.Sprintf(`
resource "github_actions_variable" "test" {
  repository    = "%s"
  variable_name = "TEST"
  value         = "%%s"
}
`, repo.GetName())

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config: fmt.Sprintf(config, "my-value"),
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.ExpectKnownValue("github_actions_variable.test", tfjsonpath.New("repository_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_actions_variable.test", tfjsonpath.New("created_at"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_actions_variable.test", tfjsonpath.New("updated_at"), knownvalue.NotNull()),
					},
				},
				{
					Config: fmt.Sprintf(config, "my-value-2"),
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction("github_actions_variable.test", plancheck.ResourceActionUpdate),
						},
					},
				},
				{
					ResourceName:      "github_actions_variable.test",
					ImportState:       true,
					ImportStateVerify: true,
				},
			},
		})
	})

	t.Run("updates_renamed_repo", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		newRepoName := fmt.Sprintf("%s-updated", repo.GetName())

		config := `
resource "github_actions_variable" "test" {
  repository    = "%s"
  variable_name = "TEST"
  value         = "my-value"
}
`

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config: fmt.Sprintf(config, repo.GetName()),
				},
				{
					PreConfig: func() {
						mustRenameTestRepository(t, repo, newRepoName)
					},
					Config: fmt.Sprintf(config, newRepoName),
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction("github_actions_variable.test", plancheck.ResourceActionUpdate),
						},
					},
				},
			},
		})
	})

	t.Run("moves_to_changed_repo", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		repo2 := mustCreateTestRepository(t)

		config := `
resource "github_actions_variable" "test" {
  repository    = "%s"
  variable_name = "TEST"
  value         = "my-value"
}
`

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config: fmt.Sprintf(config, repo.GetName()),
				},
				{
					Config: fmt.Sprintf(config, repo2.GetName()),
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction("github_actions_variable.test", plancheck.ResourceActionUpdate),
						},
					},
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.ExpectKnownValue("github_actions_variable.test", tfjsonpath.New("repository_id"), knownvalue.Int64Exact(repo2.GetID())),
					},
					Check: testAccCheckGithubActionsVariableAbsent(t, repo.GetName(), "TEST"),
				},
			},
		})
	})

	t.Run("moves_to_repo_created_in_same_apply", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		newRepoName := fmt.Sprintf("%s%s", testResourcePrefix, acctest.RandString(testRandomIDLength))

		config := fmt.Sprintf(`
resource "github_actions_variable" "test" {
  repository    = "%s"
  variable_name = "TEST"
  value         = "my-value"
}
`, repo.GetName())

		configMoved := fmt.Sprintf(`
resource "github_repository" "test" {
  name       = "%s"
  visibility = "private"
}

resource "github_actions_variable" "test" {
  repository    = github_repository.test.name
  variable_name = "TEST"
  value         = "my-value"
}
`, newRepoName)

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config: config,
				},
				{
					Config: configMoved,
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction("github_actions_variable.test", plancheck.ResourceActionUpdate),
						},
					},
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.CompareValuePairs("github_actions_variable.test", tfjsonpath.New("repository_id"), "github_repository.test", tfjsonpath.New("repo_id"), compare.ValuesSame()),
					},
					Check: testAccCheckGithubActionsVariableAbsent(t, repo.GetName(), "TEST"),
				},
			},
		})
	})

	t.Run("errors_if_variable_already_exists", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		varName := "TEST"

		mustCreateTestRepositoryVariable(t, repo, &varName, nil)

		config := fmt.Sprintf(`
resource "github_actions_variable" "test" {
  repository    = "%s"
  variable_name = "%s"
  value         = "my-value"
}
`, repo.GetName(), varName)

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config:      config,
					ExpectError: regexp.MustCompile(`Variable already exists`),
				},
			},
		})
	})
}

// testAccCheckGithubActionsVariableAbsent checks that the repository has no
// actions variable named varName.
func testAccCheckGithubActionsVariableAbsent(t *testing.T, repoName, varName string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		_, _, err := testAccConf.meta.v3client.Actions.GetRepoVariable(t.Context(), testAccConf.meta.name, repoName, varName)
		if err == nil {
			return fmt.Errorf("actions variable %s still exists in repository %s", varName, repoName)
		}
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
}

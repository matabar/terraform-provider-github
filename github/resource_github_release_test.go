package github

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestAccGithubReleaseResource(t *testing.T) {
	t.Parallel()

	skipUnauthenticated(t)

	t.Run("with_defaults", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)

		config := fmt.Sprintf(`
resource "github_release" "test" {
  repository = "%s"
  tag_name   = "v1.0.0"
}
`, repo.GetName())

		configLive := fmt.Sprintf(`
resource "github_release" "test" {
  repository = "%s"
  tag_name   = "v1.0.0"
  draft      = false
	prerelease = false
}
`, repo.GetName())

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config: config,
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("repository_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("release_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("node_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("created_at"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("published_at"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("html_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("assets_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("upload_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("tarball_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("zipball_url"), knownvalue.NotNull()),
					},
				},
				{
					ResourceName:            "github_release.test",
					ImportState:             true,
					ImportStateVerify:       true,
					ImportStateIdPrefix:     fmt.Sprintf("%s:", repo.GetName()),
					ImportStateVerifyIgnore: []string{"name", "body"},
				},
				{
					Config: configLive,
				},
			},
		})
	})

	t.Run("with_options", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		branchName := mustCreateTestRepositoryBranch(t, repo)

		config := fmt.Sprintf(`
resource "github_release" "test" {
  repository       = "%s"
  tag_name         = "v1.0.0"
	target_commitish = "%s"
  name             = "My Release"
	body             = "Release notes"
  draft            = false
	prerelease       = false
}
`, repo.GetName(), branchName)

		resource.Test(t, resource.TestCase{
			ProviderFactories: providerFactories,
			Steps: []resource.TestStep{
				{
					Config: config,
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("repository_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("release_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("node_id"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("created_at"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("published_at"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("html_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("assets_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("upload_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("tarball_url"), knownvalue.NotNull()),
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("zipball_url"), knownvalue.NotNull()),
					},
				},
				{
					ResourceName:            "github_release.test",
					ImportState:             true,
					ImportStateVerify:       true,
					ImportStateIdPrefix:     fmt.Sprintf("%s:", repo.GetName()),
					ImportStateVerifyIgnore: []string{"name", "body"},
				},
			},
		})
	})

	t.Run("moves_to_changed_repo", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		repo2 := mustCreateTestRepository(t)

		config := `
resource "github_release" "test" {
  repository = "%s"
  tag_name   = "v1.0.0"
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
							plancheck.ExpectResourceAction("github_release.test", plancheck.ResourceActionUpdate),
						},
					},
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("repository_id"), knownvalue.Int64Exact(repo2.GetID())),
					},
					Check: testAccCheckGithubReleaseAbsent(t, repo.GetName(), "v1.0.0"),
				},
			},
		})
	})

	t.Run("moves_to_repo_created_in_same_apply", func(t *testing.T) {
		t.Parallel()

		repo := mustCreateTestRepository(t)
		newRepoName := fmt.Sprintf("%s%s", testResourcePrefix, acctest.RandString(testRandomIDLength))

		config := fmt.Sprintf(`
resource "github_release" "test" {
  repository = "%s"
  tag_name   = "v1.0.0"
}
`, repo.GetName())

		configMoved := fmt.Sprintf(`
resource "github_repository" "test" {
  name       = "%s"
  visibility = "private"
  auto_init  = true
}

resource "github_release" "test" {
  repository = github_repository.test.name
  tag_name   = "v1.0.0"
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
							plancheck.ExpectResourceAction("github_release.test", plancheck.ResourceActionUpdate),
						},
					},
					ConfigStateChecks: []statecheck.StateCheck{
						statecheck.ExpectKnownValue("github_release.test", tfjsonpath.New("repository_id"), knownvalue.NotNull()),
					},
					Check: testAccCheckGithubReleaseAbsent(t, repo.GetName(), "v1.0.0"),
				},
			},
		})
	})
}

// testAccCheckGithubReleaseAbsent checks that the repository has no release
// for the tag.
func testAccCheckGithubReleaseAbsent(t *testing.T, repoName, tag string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		_, _, err := testAccConf.meta.v3client.Repositories.GetReleaseByTag(t.Context(), testAccConf.meta.name, repoName, tag)
		if err == nil {
			return fmt.Errorf("release %s still exists in repository %s", tag, repoName)
		}
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
}

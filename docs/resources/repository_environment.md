---
page_title: "github_repository_environment (Resource) - GitHub"
description: |-
  Creates and manages environments for GitHub repositories
---

# github_repository_environment (Resource)

This resource allows you to create and manage environments for a GitHub repository.

~> Verify you have the correct permissions set up from the [GitHub API docs](https://docs.github.com/en/rest/deployments/environments?apiVersion=2022-11-28#create-or-update-an-environment)

~> Changing `repository` to another repository moves the environment in place: the update creates it in the new repository, with its reviewers, wait timer and deployment branch policy settings, and then deletes it from the old one. If the old repository is already deleted or archived, nothing is deleted from it. A renamed repository updates the environment in place. A rename or a move changes the resource `id`, which the plan still shows with its old value, so reference `repository` and `environment` rather than `id` from other resources. Reviewers that are teams must have access to the new repository.

## Example Usage

```terraform
data "github_user" "current" {
  username = ""
}

resource "github_repository" "example" {
  name        = "A Repository Project"
  description = "My awesome codebase"
}

resource "github_repository_environment" "example" {
  environment         = "example"
  repository          = github_repository.example.name
  prevent_self_review = true
  reviewers {
    users = [data.github_user.current.id]
  }
  deployment_branch_policy {
    protected_branches     = true
    custom_branch_policies = false
  }
}
```

## Argument Reference

The following arguments are supported:

- `environment` - (Required) The name of the environment.

- `repository` - (Required) The repository of the environment.

- `wait_timer` - (Optional) Amount of time to delay a job after the job is initially triggered.

- `can_admins_bypass` - (Optional) Can repository admins bypass the environment protections. Defaults to `true`.

- `prevent_self_review` - (Optional) Whether or not a user who created the job is prevented from approving their own job. Defaults to `false`.

### Reviewers

The `reviewers` block supports the following:

- `teams` - (Optional) Up to 6 IDs for teams who may review jobs that reference the environment. Reviewers must have at least read access to the repository. Only one of the required reviewers needs to approve the job for it to proceed.

- `users` - (Optional) Up to 6 IDs for users who may review jobs that reference the environment. Reviewers must have at least read access to the repository. Only one of the required reviewers needs to approve the job for it to proceed.

#### Deployment Branch Policy

The `deployment_branch_policy` block supports the following:

- `protected_branches` - (Required) Whether only branches with branch protection rules can deploy to this environment.

- `custom_branch_policies` - (Required) Whether only branches that match the specified name patterns can deploy to this environment.

## Attributes Reference

- `repository_id` - The ID of the repository.

## Import

This resource can be imported using an ID made of the repository name and environment name (any `:` in the environment name need to be escaped as `??`) separated by a `:`.

### Import Block

The following import block imports an environment called `myenv` for the repo `myrepo` to a `github_repository_environment` resource named `example`.

```terraform
import {
  to = github_repository_environment.example
  id = "myrepo:myenv"
}
```

### Import Command

The following command imports an environment called `myenv` for the repo `myrepo` to a `github_repository_environment` resource named `example`.

```shell
terraform import github_repository_environment.example myrepo:myenv
```

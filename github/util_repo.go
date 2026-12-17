package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/google/go-github/v92/github"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// checkRepositoryBranchExists tests if a branch exists in a repository.
func checkRepositoryBranchExists(ctx context.Context, client *github.Client, owner, repo, branch string) error {
	tflog.Debug(ctx, "Checking if branch exists", map[string]any{
		"branch": branch,
		"owner":  owner,
		"repo":   repo,
	})
	_, _, err := client.Repositories.GetBranch(ctx, owner, repo, branch, 2)
	if err != nil {
		if ghErr, ok := errors.AsType[*github.ErrorResponse](err); ok {
			if ghErr.Response.StatusCode == http.StatusNotFound {
				return fmt.Errorf("branch %s not found in repository %s/%s or repository is not readable", branch, owner, repo)
			}
		}
		return err
	}

	return nil
}

func getFileCommit(ctx context.Context, client *github.Client, owner, repo, file, branch string) (*github.RepositoryCommit, error) {
	opts := &github.CommitsListOptions{
		SHA:  branch,
		Path: file,
	}
	allCommits := []*github.RepositoryCommit{}
	for {
		commits, resp, err := client.Repositories.ListCommits(ctx, owner, repo, opts)
		if err != nil {
			return nil, err
		}

		allCommits = append(allCommits, commits...)

		if resp.NextPage == 0 {
			break
		}

		opts.Page = resp.NextPage
	}

	for _, c := range allCommits {
		sha := c.GetSHA()

		// Skip merge commits
		if strings.Contains(c.Commit.GetMessage(), "Merge branch") {
			continue
		}

		opts := &github.ListOptions{}
		allFiles := []*github.CommitFile{}
		var rc *github.RepositoryCommit
		var resp *github.Response
		var err error
		for {
			rc, resp, err = client.Repositories.GetCommit(ctx, owner, repo, sha, opts)
			if err != nil {
				return nil, err
			}

			allFiles = append(allFiles, rc.Files...)

			if resp.NextPage == 0 {
				break
			}

			opts.Page = resp.NextPage
		}

		for _, f := range allFiles {
			if f.GetFilename() == file && f.GetStatus() != "removed" {
				return rc, nil
			}
		}
	}

	return nil, fmt.Errorf("cannot find file %s in repo %s/%s", file, owner, repo)
}

// getAutolinkByKeyPrefix returns a single autolink reference by key prefix that was configured for the given repository.
func getAutolinkByKeyPrefix(ctx context.Context, client *github.Client, owner, repo, keyPrefix string) (*github.Autolink, error) {
	autolinks, err := listAutolinks(ctx, client, owner, repo)
	if err != nil {
		return nil, err
	}

	for _, autolink := range autolinks {
		if *autolink.KeyPrefix == keyPrefix {
			return autolink, nil
		}
	}

	return nil, fmt.Errorf("cannot find autolink reference %s in repo %s/%s", keyPrefix, owner, repo)
}

// listAutolinks returns all autolink references for the given repository.
func listAutolinks(ctx context.Context, client *github.Client, owner, repo string) ([]*github.Autolink, error) {
	autolinks, _, err := client.Repositories.ListAutolinks(ctx, owner, repo)
	if err != nil {
		return nil, err
	}

	return autolinks, nil
}

// isArchivedRepositoryError checks if an error is a 403 "repository archived" error.
// Returns true if the repository is archived.
func isArchivedRepositoryError(err error) bool {
	if ghErr, ok := errors.AsType[*github.ErrorResponse](err); ok {
		if ghErr.Response.StatusCode == http.StatusForbidden {
			return strings.Contains(strings.ToLower(ghErr.Message), "archived")
		}
	}
	return false
}

// handleArchivedRepositoryError handles errors for operations on archived repositories.
// If the repository is archived, it logs a message and returns nil, otherwise, it returns the original error.
func handleArchivedRepositoryError(err error, operation, resource, owner, repo string) error {
	if err == nil {
		return nil
	}

	if isArchivedRepositoryError(err) {
		log.Printf("[INFO] Skipping %s of %s from archived repository %s/%s", operation, resource, owner, repo)
		return nil
	}

	return err
}

// handleArchivedRepoDelete is a convenience wrapper for handleArchivedRepositoryError
// specifically for delete operations, which is the most common use case.
func handleArchivedRepoDelete(err error, resourceType, resourceName, owner, repo string) error {
	return handleArchivedRepositoryError(err, "deletion", fmt.Sprintf("%s %s", resourceType, resourceName), owner, repo)
}

// repositoryChange describes how the repository argument of an existing resource changed in an update.
type repositoryChange struct {
	// oldName is the repository name in the prior state.
	oldName string
	// newName is the repository name in the configuration.
	newName string
	// newID is the ID of the repository that newName resolves to; it is 0 when the repository did not change.
	newID int64
	// moved is set when newName resolves to another repository than the one in the prior state, so the object has to
	// be created in the new repository and deleted from the old one. It is not set for a rename.
	moved bool
}

// resolveRepositoryChange resolves the repository an existing resource names during its update, for a resource that
// plans repository changes with diffRepositoryMove. It compares the ID of the repository the new name resolves to
// with the repository_id in the prior state: the same ID is a rename, which only changes state (it sets repository_id
// here, and the caller sets an ID that embeds the repository name), and another ID is a move, which the caller
// performs with moveRepositoryResource. A prior state without a repository_id is compared by looking up the old name,
// which GitHub redirects to a renamed repository; a move is assumed only when the old name is not found, so a rename
// never deletes the object through the old name. If a lookup fails, the prior state is kept. It returns the zero
// value, and makes no API call, when the repository argument did not change.
func resolveRepositoryChange(ctx context.Context, d *schema.ResourceData, meta *Owner) (repositoryChange, error) {
	if !d.HasChange("repository") {
		return repositoryChange{}, nil
	}

	o, n := d.GetChange("repository")
	oldName, _ := o.(string)
	newName, _ := n.(string)

	repo, _, err := meta.v3client.Repositories.Get(ctx, meta.name, newName)
	if err != nil {
		// Keep the prior state, which still describes the object in the old repository.
		d.Partial(true)
		return repositoryChange{}, fmt.Errorf("failed to look up repository %s: %w", newName, err)
	}

	oldIDV, _ := d.GetChange("repository_id")
	oldID, _ := oldIDV.(int)

	if oldID == 0 {
		oldRepo, _, err := meta.v3client.Repositories.Get(ctx, meta.name, oldName)
		switch {
		case err == nil:
			oldID = int(oldRepo.GetID())
		case isNotFoundError(err):
			tflog.Debug(ctx, "No repository ID in state and old repository not found, treating the change as a move.", map[string]any{"old_repository": oldName})
		default:
			d.Partial(true)
			return repositoryChange{}, fmt.Errorf("failed to look up repository %s: %w", oldName, err)
		}
	}

	change := repositoryChange{
		oldName: oldName,
		newName: newName,
		newID:   repo.GetID(),
		moved:   oldID == 0 || int64(oldID) != repo.GetID(),
	}

	tflog.Debug(ctx, "Resolved repository change.", map[string]any{
		"old_repository":    oldName,
		"old_repository_id": oldID,
		"new_repository":    newName,
		"new_repository_id": change.newID,
		"moved":             change.moved,
	})

	if !change.moved {
		// The plan leaves repository_id unknown when the renamed repository could not be read at plan time.
		if err := d.Set("repository_id", oldID); err != nil {
			return repositoryChange{}, err
		}
	}

	return change, nil
}

// moveRepositoryResource moves the object of a resource to the repository in change. It calls create with the new
// repository name, and create returns the resource ID of the new object, which may come from the create response.
// Then it sets the resource ID and repository_id to the new object's, and calls remove with the old repository name
// and the resource ID from before the move, so remove deletes the old object and never the new one; remove must not
// read the old object's ID from d. Creating first means a failure never loses the object: if create fails, the prior
// state is kept, and if remove fails, the state points at the new object and the error names the leftover in the old
// repository. The old repository may already be gone, or archived, in the same apply, so remove's not found and
// archived errors are ignored, as the delete paths do. Both functions are required; a resource that has nothing to
// delete in the old repository passes a remove that returns nil.
func moveRepositoryResource(ctx context.Context, d *schema.ResourceData, meta *Owner, change repositoryChange, create func(ctx context.Context, repo string) (string, error), remove func(ctx context.Context, repo, oldID string) error) error {
	oldID := d.Id()

	id, err := create(ctx, change.newName)
	if err != nil {
		// Keep the prior state, which still describes the object in the old repository.
		d.Partial(true)
		return fmt.Errorf("failed to create in repository %s while moving from repository %s: %w", change.newName, change.oldName, err)
	}

	d.SetId(id)
	if err := d.Set("repository_id", int(change.newID)); err != nil {
		return err
	}

	if err := remove(ctx, change.oldName, oldID); err != nil {
		if isNotFoundError(err) {
			tflog.Info(ctx, "Old repository or its object not found while moving, nothing to delete.", map[string]any{"repository": change.oldName})
			return nil
		}

		if err := handleArchivedRepositoryError(err, "deletion", "moved resource", meta.name, change.oldName); err != nil {
			return fmt.Errorf("created in repository %s, but failed to delete from repository %s: %w", change.newName, change.oldName, err)
		}
	}

	return nil
}

// isNotFoundError reports whether err is a GitHub API 404 response.
func isNotFoundError(err error) bool {
	ghErr, ok := errors.AsType[*github.ErrorResponse](err)
	return ok && ghErr.Response.StatusCode == http.StatusNotFound
}

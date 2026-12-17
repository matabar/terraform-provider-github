---
applyTo: "github/**/*.go"
---

# Provider Source Review (Schema, State, API)

These rules apply to all provider Go source files under `github/`. Combine
with the repo-wide checklist in [`.github/copilot-instructions.md`](../copilot-instructions.md)
and the idiomatic-Go reference in
[`go.instructions.md`](go.instructions.md). Where this file disagrees
with `go.instructions.md`, this file wins for provider source under
`github/`.

The `applyTo` glob above also matches test files
(`github/**/*_test.go`). That overlap is intentional: tests do exercise
schema-shaped code paths and the rules here are still useful context.
On test files, however, the test-focused guidance in
[`tests.instructions.md`](tests.instructions.md) takes precedence, and
the schema, CRUD, and API-safety bullets in this file should be treated
as background - flag them only when the test really is touching that
code (for example, hand-rolled pagination in an acceptance test).

## Schema Changes Are User-Visible

Any change to `schema.Schema` (`Type`, `Optional`, `Required`, `Computed`,
`ForceNew`, `Default`, `Sensitive`, `Description`) is potentially breaking.
Flag all schema diffs and verify:

- Attribute removals or renames have a deprecation cycle or `moved`/state
  migration guidance.
- `Optional` → `Required` transitions are called out as breaking.
- New `ForceNew` flags on existing attributes are called out as breaking
  (forces resource replacement).
- New attributes are `Optional` with a `Default` where reasonable to avoid
  forcing existing users to update their configs.
- All attributes carry a `Description` string (used for docs generation).
- Attributes accepting bounded values declare `ValidateDiagFunc` so
  invalid input fails at plan time, not apply time. `ValidateFunc` is
  deprecated and not allowed in this repo - do not suggest it.
- Attributes holding tokens, secrets, or private keys are marked
  `Sensitive: true`.

## Repository as a Required Argument

When a resource accepts a repository name as a required argument, follow
the provider's rename-safe convention so users can rename a repository
without triggering a destroy/recreate cycle:

- Name the attribute `repository` (not `repo`, not `repository_name`).
- Do **not** mark `repository` as `ForceNew`, even when the underlying
  object has to be created again in another repository. A `repository`
  change never replaces the resource: the update below renames or moves
  it.
- Add a `Computed` attribute called `repository_id` that holds the
  GitHub repository's numeric ID.
- Set `CustomizeDiff: diffRepositoryMove(...)` on the resource (or
  include it via `customdiff.All(...)` when multiple `CustomizeDiff` funcs
  are needed), passing the computed attributes that change when the
  object is created again in another repository (for example
  `created_at`). An optional and computed attribute in that list, such
  as a secret's `key_id`, is marked unknown only when the configuration
  does not set it. It never forces a replacement for a `repository`
  change: it plans an update and marks `repository_id` and those
  attributes unknown, unless the new name already resolves to the stored
  `repository_id` at plan time (a rename). A CustomizeDiff must give the
  same action at plan and at apply, and a repository that cannot be read
  at plan time (an unknown name, or one created in the same apply) can
  exist with another ID by apply, so only an update is consistent.
- In Update, call `resolveRepositoryChange`. A rename (same repository
  ID) only updates state, including an ID that embeds the repository
  name. A move (another ID) goes through `moveRepositoryResource`, which
  creates the object in the new repository first and then deletes it from
  the old one, ignoring not found and archived errors there, because the
  old repository may be deleted or archived in the same apply. Its
  `create` returns the new object's resource ID (which may come from the
  create response), and its `remove` gets the resource ID from before the
  move: delete the old object with that ID or with values read before the
  call, never with the ID in `d`, which already names the new object. Both
  are required; a resource with nothing to delete in the old repository
  passes a `remove` that returns nil. A rename or a move changes an `id`
  that embeds the repository name, and a move changes one that comes
  from the create response, while the plan still shows its prior value
  (the SDK only plans `id` unknown on create or replace). Terraform
  accepts that from this legacy SDK provider, but a consumer of `id` from
  a framework provider, such as `terraform_data`, fails the apply with an
  inconsistent final plan. Say so in the resource's docs.
- Unit test the plan for a rename, another repository, a repository not
  found and an unknown name (all updates), and the Update calls and their
  order against a mock API, by adding the resource to
  `repositoryMoveTestResources` in `util_diff_test.go`. Each entry gives
  the resource's own requests for the update of a rename, the create and
  read of a move and the delete from the old repository, so the shared
  cases in `TestDiffRepositoryMove` and `TestRepositoryMoveUpdate` run
  against it; extend the entry's fields where a resource needs more.
- A resource that cannot move marks `repository` as `ForceNew` in its
  schema instead; `diffRepositoryMove` is the only repository CustomizeDiff.

Flag any new resource that takes a repository as required input but is
missing this pattern.

## State and Drift

- Read functions must populate every state attribute from API responses so
  `terraform import` works from the resource ID alone.
- Verify the read path does not produce values that differ from what create/
  update wrote (causes perpetual diffs).
- Watch list/set ordering: prefer `schema.TypeSet` or stable sort when the
  GitHub API does not return deterministic order.
- Empty vs. null handling must be intentional and consistent between create,
  read, and update.
- Diff suppression (`DiffSuppressFunc`) and normalization should be reviewed
  for correctness whenever schema is touched.

## CRUD Behavior

- All CRUD functions (`Create`, `Read`, `Update`, `Delete`, and the
  importer) must use their `*Context` variants
  (`CreateContext`/`ReadContext`/`UpdateContext`/`DeleteContext` and
  `StateContext` on importers) and return `diag.Diagnostics`. Flag any
  new resource that uses the deprecated non-context variants.
- Update paths must not accidentally force resource replacement or wipe
  optional fields that the user did not change.
- Nil-check API response fields before dereferencing.
- Classify errors:
  - In **Read**, a 404 from GitHub means "remove from state" - call
    `d.SetId("")` and return nil. Other errors should bubble up.
  - In **Delete**, a 404 from GitHub means the object is already gone -
    treat it as success and return nil, not as an error.
  - Other unexpected status codes should bubble up.
- Respect `context.Context` cancellation and any configured timeouts.

## Repository-Specific: No Read-After-Write

**Do not flag** create or update functions that return `nil` instead of
calling the resource's read function. This is intentional in this provider to
minimize API calls against GitHub rate limits and to avoid stale reads from
eventually-consistent endpoints. See
[#2892](https://github.com/integrations/terraform-provider-github/issues/2892).

## API Safety and Performance

- Flag new N+1 access patterns over GitHub APIs.

- Verify pagination is handled on any endpoint that returns a list.

  Prefer the iterator pattern that `google/go-github` exposes via its
  generated `*Iter` methods, which return `iter.Seq2[T, error]` and
  walk every page automatically:

  ```go
  for item, err := range client.SomeService.ListSomethingIter(ctx, owner, repo, opts) {
      if err != nil {
          return err
      }
      // use item
  }
  ```

  The older `ListOptions{} + resp.NextPage` loop is still acceptable
  in existing code, but flag new pagination code that hand-rolls the
  `NextPage` loop when a corresponding `*Iter` method exists on the
  client.

- Check for rate-limit-sensitive loops; consider caching or batching where
  appropriate.

- Sensitive values must never appear in log output, even at debug/trace
  level.

## Security

- Token, credential, and webhook secret handling must follow least
  privilege.
- New API calls should document the GitHub permission scope they require.
- Do not hardcode secrets anywhere in source.

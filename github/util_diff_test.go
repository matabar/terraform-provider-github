package github

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"testing"

	"github.com/google/go-github/v92/github"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"golang.org/x/crypto/nacl/box"
)

// testResourceConfig builds a configuration for r from attrs, with every
// other attribute of the resource left null, keeping the raw value in
// CtyValue.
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

	obj := cty.ObjectVal(vals)
	config := terraform.NewResourceConfigShimmed(obj, block)
	config.CtyValue = obj

	return config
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
	// afterMove holds the state attributes expected after a successful move
	// that differ from afterUpdate, such as the key ID of a secret encrypted
	// for the new repository. It may be nil.
	afterMove map[string]string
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

// testSecretKey is a repository public key that the mock API returns, with
// its private key to check what the provider encrypted with it.
type testSecretKey struct {
	id         string
	publicKey  *[32]byte
	privateKey *[32]byte
}

// newTestSecretKey returns a new key pair with the key ID id.
func newTestSecretKey(id string) testSecretKey {
	publicKey, privateKey, err := box.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return testSecretKey{id: id, publicKey: publicKey, privateKey: privateKey}
}

// The public keys of the repository before a move, which a rename keeps, and
// of the repository after a move.
var (
	secretMoveOldKey = newTestSecretKey("key-42")
	secretMoveNewKey = newTestSecretKey("key-43")
)

// secretMoveValue is the plaintext value of the secrets in
// repositoryMoveTestResources.
const secretMoveValue = "super_secret_value"

// secretMoveBody is the secret the mock API returns after a rename or a move,
// with the timestamps in secretAfterUpdate.
const secretMoveBody = `{"name": "TEST", "created_at": "2026-02-01T00:00:00Z", "updated_at": "2026-02-01T00:00:00Z"}`

// secretMoveState and secretMoveConfig are the prior state and configuration
// attributes of a secret named TEST with a plaintext value, besides those of
// its scope (such as an environment).
var (
	secretMoveState = map[string]string{
		"secret_name":       "TEST",
		"value":             secretMoveValue,
		"key_id":            secretMoveOldKey.id,
		"created_at":        "2026-01-01 00:00:00 +0000 UTC",
		"updated_at":        "2026-01-01 00:00:00 +0000 UTC",
		"remote_updated_at": "2026-01-01 00:00:00 +0000 UTC",
	}
	secretMoveConfig = map[string]cty.Value{
		"secret_name": cty.StringVal("TEST"),
		"value":       cty.StringVal(secretMoveValue),
	}
)

// secretAfterUpdate holds the state attributes expected after a rename; a
// move overrides key_id with the new repository's key.
var secretAfterUpdate = map[string]string{
	"key_id":            secretMoveOldKey.id,
	"created_at":        "2026-02-01 00:00:00 +0000 UTC",
	"updated_at":        "2026-02-01 00:00:00 +0000 UTC",
	"remote_updated_at": "2026-02-01 00:00:00 +0000 UTC",
}

// secretMoveTestResource returns the entry of a repository secret resource
// whose secrets live under path in a repository, such as
// "/actions/secrets", with the public key at path + "/public-key". A rename
// encrypts the value with the key of the repository, which it keeps, and a
// move encrypts it with the key of the new repository.
func secretMoveTestResource(name string, res func() *schema.Resource, path string, scopeState map[string]string, scopeConfig map[string]cty.Value, id func(repo string) string) repositoryMoveTestResource {
	put := func(repo string, key testSecretKey, status int, errBody string) []*mockResponse {
		publicKey := fmt.Sprintf(`{"key_id": %q, "key": %q}`, key.id, base64.StdEncoding.EncodeToString(key.publicKey[:]))
		return []*mockResponse{
			{ExpectedUri: "/repos/owner/" + repo + path + "/public-key", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: publicKey},
			{ExpectedUri: "/repos/owner/" + repo + path + "/TEST", ExpectedMethod: "PUT", CheckBody: checkSecretBody(key), StatusCode: status, ResponseBody: errorBodyFor(status, errBody)},
		}
	}
	read := func(repo string) []*mockResponse {
		return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + path + "/TEST", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: secretMoveBody}}
	}

	state := maps.Clone(secretMoveState)
	maps.Copy(state, scopeState)
	config := maps.Clone(secretMoveConfig)
	maps.Copy(config, scopeConfig)

	return repositoryMoveTestResource{
		name:     name,
		res:      res,
		state:    state,
		config:   config,
		computed: []string{"created_at", "updated_at", "remote_updated_at", "key_id"},
		id:       func(repo string, _ bool) string { return id(repo) },
		update: func(repo string) []*mockResponse {
			return append(put(repo, secretMoveOldKey, http.StatusNoContent, ""), read(repo)...)
		},
		create: func(repo string, status int, errBody string) []*mockResponse {
			return put(repo, secretMoveNewKey, status, errBody)
		},
		read: read,
		remove: func(repo string, status int, errBody string) []*mockResponse {
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + path + "/TEST", ExpectedMethod: "DELETE", StatusCode: status, ResponseBody: errorBodyFor(status, errBody)}}
		},
		afterUpdate: secretAfterUpdate,
		afterMove:   map[string]string{"key_id": secretMoveNewKey.id},
	}
}

// checkSecretBody returns a check that a request sets secretMoveValue
// encrypted with key, and names key's ID.
func checkSecretBody(key testSecretKey) func(body []byte) error {
	return func(body []byte) error {
		var req github.SecretRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return err
		}
		if req.KeyID != key.id {
			return fmt.Errorf("key_id = %q, want %q", req.KeyID, key.id)
		}
		encrypted, err := base64.StdEncoding.DecodeString(req.EncryptedValue)
		if err != nil {
			return err
		}
		plaintext, ok := box.OpenAnonymous(nil, encrypted, key.publicKey, key.privateKey)
		if !ok {
			return fmt.Errorf("encrypted_value does not decrypt with key %s", key.id)
		}
		if string(plaintext) != secretMoveValue {
			return fmt.Errorf("encrypted_value decrypts to %q, want %q", plaintext, secretMoveValue)
		}
		return nil
	}
}

// releaseMoveTestResource returns the entry of github_release. Its resource
// ID is the release ID, which a move takes from the response that creates the
// release in the new repository (200), so the delete from the old repository
// must use the ID from the prior state (100). The release is not read after an
// update or a move, because the responses that update or create it fill the
// computed attributes.
func releaseMoveTestResource() repositoryMoveTestResource {
	checkCreate := func(body []byte) error {
		var req github.CreateReleaseRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return err
		}
		if req.TagName != "v1.0.0" || req.GetTargetCommitish() != "main" || req.GetDraft() || req.GetPrerelease() || req.GetName() != "My Release" {
			return fmt.Errorf("unexpected create request: %s", body)
		}
		return nil
	}

	return repositoryMoveTestResource{
		name: "github_release",
		res:  resourceGithubRelease,
		state: map[string]string{
			"tag_name":               "v1.0.0",
			"target_commitish":       "main",
			"name":                   "My Release",
			"draft":                  "false",
			"prerelease":             "false",
			"generate_release_notes": "false",
			"release_id":             "100",
			"node_id":                "node-100",
		},
		config: map[string]cty.Value{
			"tag_name":               cty.StringVal("v1.0.0"),
			"target_commitish":       cty.StringVal("main"),
			"name":                   cty.StringVal("My Release"),
			"draft":                  cty.False,
			"prerelease":             cty.False,
			"generate_release_notes": cty.False,
		},
		computed: []string{"release_id", "node_id", "created_at", "published_at", "url", "html_url", "assets_url", "upload_url", "zipball_url", "tarball_url"},
		id: func(_ string, moved bool) string {
			if moved {
				return "200"
			}
			return "100"
		},
		update: func(repo string) []*mockResponse {
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/releases/100", ExpectedMethod: "PATCH", StatusCode: http.StatusOK, ResponseBody: `{"id": 100, "node_id": "node-100-updated"}`}}
		},
		create: func(repo string, status int, errBody string) []*mockResponse {
			body := errBody
			if status >= 200 && status < 300 {
				body = `{"id": 200, "node_id": "node-200"}`
			}
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/releases", ExpectedMethod: "POST", CheckBody: checkCreate, StatusCode: status, ResponseBody: body}}
		},
		read: func(string) []*mockResponse { return nil },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/releases/100", ExpectedMethod: "DELETE", StatusCode: status, ResponseBody: errorBodyFor(status, errBody)}}
		},
		afterUpdate: map[string]string{"node_id": "node-100-updated"},
		afterMove:   map[string]string{"node_id": "node-200", "release_id": "200"},
	}
}

// branchDefaultMoveSteps returns the step that sets the default branch of
// repo to "main", which is both the update of a rename and the create of a
// move. GitHub answers with the repository; the resource makes no read after
// it.
func branchDefaultMoveSteps(repo string, status int, errBody string) []*mockResponse {
	body := errBody
	if status >= 200 && status < 300 {
		body = `{"id": 43, "name": "` + repo + `", "default_branch": "main"}`
	}
	return []*mockResponse{{
		ExpectedUri:    "/repos/owner/" + repo,
		ExpectedMethod: "PATCH",
		ExpectedBody:   []byte(`{"default_branch":"main"}`),
		StatusCode:     status,
		ResponseBody:   body,
	}}
}

// privateReportingSteps returns the request that enables private
// vulnerability reporting in a repository, answered with status. GitHub
// answers it with no body, so a failing create is not exercised for this
// resource beyond its status.
func privateReportingSteps(method string, status int) func(repo string) []*mockResponse {
	return func(repo string) []*mockResponse {
		return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/private-vulnerability-reporting", ExpectedMethod: method, StatusCode: status, ResponseBody: errorBodyFor(status, `{"message": "Already exists"}`)}}
	}
}

// environmentMoveBody is the environment the mock API returns after a
// create or update of an environment.
const environmentMoveBody = `{"name": "prod"}`

// checkEnvironmentBody checks that a request that creates or updates an
// environment sends the wait timer and the reviewers of the configuration, so
// a move creates the environment in the new repository with its settings.
func checkEnvironmentBody(body []byte) error {
	var req struct {
		WaitTimer *int `json:"wait_timer"`
		Reviewers []struct {
			Type string `json:"type"`
			ID   int64  `json:"id"`
		} `json:"reviewers"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return err
	}
	if req.WaitTimer == nil || *req.WaitTimer != 30 {
		return fmt.Errorf("wait_timer = %v, want 30", req.WaitTimer)
	}
	if len(req.Reviewers) != 1 || req.Reviewers[0].Type != "User" || req.Reviewers[0].ID != 7 {
		return fmt.Errorf("reviewers = %v, want the user 7", req.Reviewers)
	}
	return nil
}

// environmentMoveSteps returns the step of one request to path in a
// repository with the given method, answered with status. A request that
// creates or updates the environment checks its body with
// checkEnvironmentBody.
func environmentMoveSteps(method, path string) func(repo string, status int, errBody string) []*mockResponse {
	return func(repo string, status int, errBody string) []*mockResponse {
		step := &mockResponse{ExpectedUri: "/repos/owner/" + repo + path, ExpectedMethod: method, StatusCode: status, ResponseBody: errorBodyFor(status, errBody)}
		if method == "PUT" {
			step.CheckBody = checkEnvironmentBody
			if status >= 200 && status < 300 {
				step.ResponseBody = environmentMoveBody
			}
		}
		return []*mockResponse{step}
	}
}

// policyMoveBody returns the deployment branch policy the mock API returns
// with the given ID.
func policyMoveBody(id int) string {
	return fmt.Sprintf(`{"id": %d, "name": "main", "type": "branch"}`, id)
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
	{
		name: "github_branch_default",
		res:  resourceGithubBranchDefault,
		state: map[string]string{
			"branch": "main",
			"rename": "false",
		},
		config: map[string]cty.Value{
			"branch": cty.StringVal("main"),
		},
		id:     func(repo string, _ bool) string { return repo },
		update: func(repo string) []*mockResponse { return branchDefaultMoveSteps(repo, http.StatusOK, "") },
		create: branchDefaultMoveSteps,
		// The update makes no read, and the old repository keeps its default
		// branch, so a move deletes nothing from it.
		read:        func(string) []*mockResponse { return nil },
		remove:      func(string, int, string) []*mockResponse { return nil },
		afterUpdate: map[string]string{"branch": "main"},
	},
	secretMoveTestResource("github_actions_secret", resourceGithubActionsSecret, "/actions/secrets", nil, nil,
		func(repo string) string { return repo + ":TEST" }),
	secretMoveTestResource("github_actions_environment_secret", resourceGithubActionsEnvironmentSecret, "/environments/prod/secrets",
		map[string]string{"environment": "prod"}, map[string]cty.Value{"environment": cty.StringVal("prod")},
		func(repo string) string { return repo + ":prod:TEST" }),
	secretMoveTestResource("github_dependabot_secret", resourceGithubDependabotSecret, "/dependabot/secrets", nil, nil,
		func(repo string) string { return repo + ":TEST" }),
	collaboratorsMoveTestResource(),
	{
		name:  "github_repository_private_vulnerability_reporting",
		res:   resourceGithubRepositoryPrivateVulnerabilityReporting,
		state: map[string]string{"enabled": "true"},
		config: map[string]cty.Value{
			"enabled": cty.True,
		},
		// The ID is the ID of the repository.
		id: func(repo string, moved bool) string {
			if moved {
				return "43"
			}
			return "42"
		},
		update: privateReportingSteps("PUT", http.StatusNoContent),
		create: func(repo string, status int, errBody string) []*mockResponse {
			return privateReportingSteps("PUT", status)(repo)
		},
		read: func(string) []*mockResponse { return nil },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/private-vulnerability-reporting", ExpectedMethod: "DELETE", StatusCode: status, ResponseBody: errorBodyFor(status, errBody)}}
		},
	},
	{
		// The reviewers are in the configuration only: the state of a set
		// is keyed by hashes the test does not need to reproduce, and a
		// plan that adds them still sends them with the update.
		name: "github_repository_environment",
		res:  resourceGithubRepositoryEnvironment,
		state: map[string]string{
			"environment":       "prod",
			"can_admins_bypass": "true",
			"wait_timer":        "30",
		},
		config: map[string]cty.Value{
			"environment": cty.StringVal("prod"),
			"wait_timer":  cty.NumberIntVal(30),
			"reviewers": cty.ListVal([]cty.Value{cty.ObjectVal(map[string]cty.Value{
				"teams": cty.NullVal(cty.Set(cty.Number)),
				"users": cty.SetVal([]cty.Value{cty.NumberIntVal(7)}),
			})}),
		},
		computed: nil,
		id:       func(repo string, _ bool) string { return repo + ":prod" },
		update: func(repo string) []*mockResponse {
			return environmentMoveSteps("PUT", "/environments/prod")(repo, http.StatusOK, "")
		},
		create: func(repo string, status int, errBody string) []*mockResponse {
			return environmentMoveSteps("PUT", "/environments/prod")(repo, status, errBody)
		},
		read: func(string) []*mockResponse { return nil },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			return environmentMoveSteps("DELETE", "/environments/prod")(repo, status, errBody)
		},
		afterUpdate: map[string]string{"wait_timer": "30"},
	},
	{
		name: "github_repository_environment_deployment_policy",
		res:  resourceGithubRepositoryEnvironmentDeploymentPolicy,
		state: map[string]string{
			"environment":    "prod",
			"branch_pattern": "main",
			"policy_id":      "5",
		},
		config: map[string]cty.Value{
			"environment":    cty.StringVal("prod"),
			"branch_pattern": cty.StringVal("main"),
		},
		computed: []string{"policy_id"},
		id: func(repo string, moved bool) string {
			if moved {
				return repo + ":prod:77"
			}
			return repo + ":prod:5"
		},
		update: func(repo string) []*mockResponse {
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/environments/prod/deployment-branch-policies/5", ExpectedMethod: "PUT", ExpectedBody: []byte(`{"name":"main"}`), StatusCode: http.StatusOK, ResponseBody: policyMoveBody(5)}}
		},
		create: func(repo string, status int, errBody string) []*mockResponse {
			body := errBody
			if status >= 200 && status < 300 {
				body = policyMoveBody(77)
			}
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/environments/prod/deployment-branch-policies", ExpectedMethod: "POST", ExpectedBody: []byte(`{"name":"main","type":"branch"}`), StatusCode: status, ResponseBody: body}}
		},
		read: func(string) []*mockResponse { return nil },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/environments/prod/deployment-branch-policies/5", ExpectedMethod: "DELETE", StatusCode: status, ResponseBody: errorBodyFor(status, errBody)}}
		},
		afterUpdate: map[string]string{"policy_id": "5"},
		afterMove:   map[string]string{"policy_id": "77"},
	},
	customPropertyMoveTestResource(),
	repositoryFileMoveTestResource(),
	releaseMoveTestResource(),
}

// customPropertyMoveTestResource returns the entry of
// github_repository_custom_property, whose value is set and cleared with a
// PATCH of the repository's property values: a rename and a move set
// "my-value", and the delete from the old repository sets null, which
// clears it. The resource reads nothing after an update.
func customPropertyMoveTestResource() repositoryMoveTestResource {
	patch := func(repo string, status int, errBody string, value any) []*mockResponse {
		return []*mockResponse{{
			ExpectedUri:    "/repos/owner/" + repo + "/properties/values",
			ExpectedMethod: "PATCH",
			CheckBody: func(body []byte) error {
				var req struct {
					Properties []struct {
						PropertyName string `json:"property_name"`
						Value        any    `json:"value"`
					} `json:"properties"`
				}
				if err := json.Unmarshal(body, &req); err != nil {
					return err
				}
				if len(req.Properties) != 1 || req.Properties[0].PropertyName != "test-property" || req.Properties[0].Value != value {
					return fmt.Errorf("properties = %+v, want test-property = %v", req.Properties, value)
				}
				return nil
			},
			StatusCode:   status,
			ResponseBody: errorBodyFor(status, errBody),
		}}
	}

	return repositoryMoveTestResource{
		name: "github_repository_custom_property",
		res:  resourceGithubRepositoryCustomProperty,
		state: map[string]string{
			"property_name":    "test-property",
			"property_type":    "string",
			"property_value.#": "1",
			fmt.Sprintf("property_value.%d", schema.HashString("my-value")): "my-value",
		},
		config: map[string]cty.Value{
			"property_name":  cty.StringVal("test-property"),
			"property_type":  cty.StringVal("string"),
			"property_value": cty.SetVal([]cty.Value{cty.StringVal("my-value")}),
		},
		id: func(repo string, _ bool) string { return "owner:" + repo + ":test-property" },
		update: func(repo string) []*mockResponse {
			return patch(repo, http.StatusNoContent, "", "my-value")
		},
		create: func(repo string, status int, errBody string) []*mockResponse {
			return patch(repo, status, errBody, "my-value")
		},
		read: func(string) []*mockResponse { return nil },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			return patch(repo, status, errBody, nil)
		},
		afterUpdate: map[string]string{},
	}
}

// The file in the mock API of github_repository_file: its content, the blob
// SHA in the prior state and after a move, and the commits.
const (
	fileMoveContent = "my-content"
	fileOldBlob     = "blob-1"
	fileNewBlob     = "blob-2"
	fileOldCommit   = "commit-1"
	fileNewCommit   = "commit-2"
)

// fileMoveRead returns the GET of README.md on main in repo, which
// answers with the file at blob, and the GET of the commit that follows it.
func fileMoveRead(repo, blob, commit string) []*mockResponse {
	file := fmt.Sprintf(`{"type": "file", "name": "README.md", "path": "README.md", "sha": %q, "encoding": "base64", "content": %q, "url": "https://api.github.com/repos/owner/%s/contents/README.md?ref=main"}`,
		blob, base64.StdEncoding.EncodeToString([]byte(fileMoveContent)), repo)
	commitBody := fmt.Sprintf(`{"sha": %q, "commit": {"message": "Add README.md", "committer": {"name": "GitHub", "email": "noreply@github.com"}}}`, commit)

	return []*mockResponse{
		{ExpectedUri: "/repos/owner/" + repo + "/contents/README.md?ref=main", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: file},
		{ExpectedUri: "/repos/owner/" + repo + "/commits/" + commit, ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: commitBody},
	}
}

// checkFileBody returns a check that a request to commit the file sets
// content, message and the branch main, and the blob SHA sha ("" for none).
func checkFileBody(content, message, sha string) func(body []byte) error {
	return func(body []byte) error {
		var req github.RepositoryContentFileOptions
		if err := json.Unmarshal(body, &req); err != nil {
			return err
		}
		if got := string(req.Content); got != content && content != "" {
			return fmt.Errorf("content = %q, want %q", got, content)
		}
		if got := req.GetMessage(); got != message {
			return fmt.Errorf("message = %q, want %q", got, message)
		}
		if got := req.GetBranch(); got != "main" {
			return fmt.Errorf("branch = %q, want main", got)
		}
		if got := req.GetSHA(); got != sha {
			return fmt.Errorf("sha = %q, want %q", got, sha)
		}
		return nil
	}
}

// repositoryFileMoveTestResource returns the entry of github_repository_file.
// A rename only reads the file again; a move commits the file to the new
// repository, on the same branch, and then deletes it from the old one with
// the blob SHA of the prior state.
func repositoryFileMoveTestResource() repositoryMoveTestResource {
	return repositoryMoveTestResource{
		name: "github_repository_file",
		res:  resourceGithubRepositoryFile,
		state: map[string]string{
			"file":           "README.md",
			"content":        fileMoveContent,
			"branch":         "main",
			"ref":            "main",
			"sha":            fileOldBlob,
			"commit_sha":     fileOldCommit,
			"commit_message": "Add README.md",
		},
		config: map[string]cty.Value{
			"file":    cty.StringVal("README.md"),
			"content": cty.StringVal(fileMoveContent),
			"branch":  cty.StringVal("main"),
		},
		computed: []string{"sha", "commit_sha", "commit_message"},
		id:       func(repo string, _ bool) string { return repo + ":README.md:main" },
		update:   func(repo string) []*mockResponse { return fileMoveRead(repo, fileOldBlob, fileOldCommit) },
		create: func(repo string, status int, errBody string) []*mockResponse {
			created := fmt.Sprintf(`{"content": {"sha": %q}, "commit": {"sha": %q}}`, fileNewBlob, fileNewCommit)
			body := errBody
			if status >= 200 && status < 300 {
				body = created
			}
			return []*mockResponse{
				{ExpectedUri: "/repos/owner/" + repo, ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "` + repo + `", "default_branch": "main"}`},
				{ExpectedUri: "/repos/owner/" + repo + "/branches/main", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"name": "main"}`},
				{ExpectedUri: "/repos/owner/" + repo + "/contents/README.md?ref=main", ExpectedMethod: "GET", StatusCode: http.StatusNotFound, ResponseBody: `{"message": "Not Found"}`},
				{ExpectedUri: "/repos/owner/" + repo + "/contents/README.md", ExpectedMethod: "PUT", CheckBody: checkFileBody(fileMoveContent, "Add README.md", ""), StatusCode: status, ResponseBody: body},
			}
		},
		read: func(repo string) []*mockResponse { return fileMoveRead(repo, fileNewBlob, fileNewCommit) },
		remove: func(repo string, status int, errBody string) []*mockResponse {
			body := errBody
			if status >= 200 && status < 300 {
				body = `{"commit": {"sha": "commit-3"}}`
			}
			return []*mockResponse{{ExpectedUri: "/repos/owner/" + repo + "/contents/README.md", ExpectedMethod: "DELETE", CheckBody: checkFileBody("", "Delete README.md", fileOldBlob), StatusCode: status, ResponseBody: body}}
		},
		afterUpdate: map[string]string{
			"content":        fileMoveContent,
			"ref":            "main",
			"sha":            fileOldBlob,
			"commit_sha":     fileOldCommit,
			"commit_message": "Add README.md",
		},
		afterMove: map[string]string{"sha": fileNewBlob, "commit_sha": fileNewCommit},
	}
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

// planInputs returns the prior state of rt in "old-repo" with the given
// repository_id ("" leaves it out) and the configuration of rt in repository.
// The state carries the raw configuration, as the SDK's plugin server sets it
// for a plan, so a diff can tell a configured attribute from a computed one.
func (rt repositoryMoveTestResource) planInputs(t *testing.T, repositoryID string, repository cty.Value) (*terraform.InstanceState, *terraform.ResourceConfig) {
	t.Helper()

	state := rt.stateIn(repositoryID)
	config := rt.configIn(t, repository)
	state.RawConfig = config.CtyValue

	return state, config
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

				state, config := rt.planInputs(t, tc.repositoryID, tc.repository)

				diff, err := r.SimpleDiff(t.Context(), state, config, meta)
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
					// A computed map is planned on its element count.
					for _, key := range []string{k, k + ".%"} {
						if a, ok := diff.Attributes[key]; ok && a != nil {
							got = a.NewComputed
						}
					}
					if got != tc.wantComputed {
						t.Errorf("%s NewComputed = %t, want %t", k, got, tc.wantComputed)
					}
				}
			})
		}
	}
}

// TestDiffRepositoryMoveKeepsConfiguredKeyID checks that a move of a secret
// whose value is encrypted in the configuration keeps the configured key_id
// in the plan, and sends the configured value and key_id to the new
// repository without fetching its public key.
func TestDiffRepositoryMoveKeepsConfiguredKeyID(t *testing.T) {
	t.Parallel()

	rt := secretMoveTestResource("github_actions_secret", resourceGithubActionsSecret, "/actions/secrets", nil, nil,
		func(repo string) string { return repo + ":TEST" })
	rt.config = map[string]cty.Value{
		"secret_name":     cty.StringVal("TEST"),
		"key_id":          cty.StringVal("configured-key"),
		"value_encrypted": cty.StringVal("ZW5jcnlwdGVk"),
	}
	delete(rt.state, "value")
	rt.state["key_id"] = "configured-key"
	rt.state["value_encrypted"] = "ZW5jcnlwdGVk"

	meta := newSequenceMockOwner(t, []*mockResponse{
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
		{ExpectedUri: "/repos/owner/new-repo/actions/secrets/TEST", ExpectedMethod: "PUT", ExpectedBody: []byte(`{"key_id":"configured-key","encrypted_value":"ZW5jcnlwdGVk"}`), StatusCode: http.StatusCreated},
		{ExpectedUri: "/repos/owner/old-repo/actions/secrets/TEST", ExpectedMethod: "DELETE", StatusCode: http.StatusNoContent},
		{ExpectedUri: "/repos/owner/new-repo/actions/secrets/TEST", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: secretMoveBody},
	})
	r := rt.res()
	state, config := rt.planInputs(t, "42", cty.StringVal("new-repo"))

	diff, err := r.SimpleDiff(t.Context(), state, config, meta)
	if err != nil {
		t.Fatalf("unexpected plan error: %v", err)
	}
	if a, ok := diff.Attributes["key_id"]; ok && a != nil && a.NewComputed {
		t.Error("key_id NewComputed = true, want the configured value kept")
	}
	if a, ok := diff.Attributes["created_at"]; !ok || a == nil || !a.NewComputed {
		t.Error("created_at NewComputed = false, want true")
	}

	got, diags := r.Apply(t.Context(), state, diff, meta)
	if diags.HasError() {
		t.Fatalf("unexpected apply error: %v", diags)
	}
	if v := got.Attributes["key_id"]; v != "configured-key" {
		t.Errorf("key_id = %q, want %q", v, "configured-key")
	}
	if v := got.Attributes["repository_id"]; v != "43" {
		t.Errorf("repository_id = %q, want %q", v, "43")
	}
}

// TestRepositoryFileMoveCommitSettings checks that moving a file commits it to
// the new repository with the configured commit message, author and email,
// and that the delete from the old repository uses them too.
func TestRepositoryFileMoveCommitSettings(t *testing.T) {
	t.Parallel()

	checkSettings := func(message, sha string) func(body []byte) error {
		return func(body []byte) error {
			var req github.RepositoryContentFileOptions
			if err := json.Unmarshal(body, &req); err != nil {
				return err
			}
			if got := req.GetMessage(); got != message {
				return fmt.Errorf("message = %q, want %q", got, message)
			}
			if req.GetSHA() != sha {
				return fmt.Errorf("sha = %q, want %q", req.GetSHA(), sha)
			}
			if req.GetBranch() != "main" {
				return fmt.Errorf("branch = %q, want main", req.GetBranch())
			}
			if req.GetAuthor().GetName() != "Ann" || req.GetCommitter().GetEmail() != "ann@example.com" {
				return fmt.Errorf("author = %v, committer = %v, want Ann <ann@example.com>", req.GetAuthor(), req.GetCommitter())
			}
			return nil
		}
	}

	rt := repositoryFileMoveTestResource()
	rt.state["commit_message"] = "custom message"
	rt.state["commit_author"] = "Ann"
	rt.state["commit_email"] = "ann@example.com"
	rt.config["commit_message"] = cty.StringVal("custom message")
	rt.config["commit_author"] = cty.StringVal("Ann")
	rt.config["commit_email"] = cty.StringVal("ann@example.com")

	responses := []*mockResponse{
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
		{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 43, "name": "new-repo"}`},
		{ExpectedUri: "/repos/owner/new-repo/branches/main", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"name": "main"}`},
		{ExpectedUri: "/repos/owner/new-repo/contents/README.md?ref=main", ExpectedMethod: "GET", StatusCode: http.StatusNotFound, ResponseBody: `{"message": "Not Found"}`},
		{ExpectedUri: "/repos/owner/new-repo/contents/README.md", ExpectedMethod: "PUT", CheckBody: checkSettings("custom message", ""), StatusCode: http.StatusCreated, ResponseBody: fmt.Sprintf(`{"commit": {"sha": %q}}`, fileNewCommit)},
		{ExpectedUri: "/repos/owner/old-repo/contents/README.md", ExpectedMethod: "DELETE", CheckBody: checkSettings("custom message", fileOldBlob), StatusCode: http.StatusOK, ResponseBody: `{"commit": {"sha": "commit-3"}}`},
	}
	responses = append(responses, fileMoveRead("new-repo", fileNewBlob, fileNewCommit)...)

	meta := newSequenceMockOwner(t, responses)
	r := rt.res()
	state, config := rt.planInputs(t, "42", cty.StringVal("new-repo"))

	diff, err := r.SimpleDiff(t.Context(), state, config, meta)
	if err != nil {
		t.Fatalf("unexpected plan error: %v", err)
	}
	if a, ok := diff.Attributes["commit_message"]; ok && a != nil && a.NewComputed {
		t.Error("commit_message NewComputed = true, want the configured value kept")
	}
	if a, ok := diff.Attributes["sha"]; !ok || a == nil || !a.NewComputed {
		t.Error("sha NewComputed = false, want true")
	}

	if _, diags := r.Apply(t.Context(), state, diff, meta); diags.HasError() {
		t.Fatalf("unexpected apply error: %v", diags)
	}
}

// TestRepositoryFileRenameWithContentChange checks that a rename that also
// changes the content updates the file in the renamed repository with the
// blob SHA of the prior state, although the plan marks sha unknown.
func TestRepositoryFileRenameWithContentChange(t *testing.T) {
	t.Parallel()

	rt := repositoryFileMoveTestResource()
	rt.config["content"] = cty.StringVal("changed")

	repo := &mockResponse{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: `{"id": 42, "name": "new-repo"}`}
	responses := []*mockResponse{
		repo, repo,
		{ExpectedUri: "/repos/owner/new-repo/contents/README.md", ExpectedMethod: "PUT", CheckBody: checkFileBody("changed", "Update README.md", fileOldBlob), StatusCode: http.StatusOK, ResponseBody: `{"commit": {"sha": "commit-4"}}`},
	}
	responses = append(responses, fileMoveRead("new-repo", fileNewBlob, "commit-4")...)

	meta := newSequenceMockOwner(t, responses)
	r := rt.res()
	state, config := rt.planInputs(t, "42", cty.StringVal("new-repo"))

	diff, err := r.SimpleDiff(t.Context(), state, config, meta)
	if err != nil {
		t.Fatalf("unexpected plan error: %v", err)
	}
	if _, diags := r.Apply(t.Context(), state, diff, meta); diags.HasError() {
		t.Fatalf("unexpected apply error: %v", diags)
	}
}

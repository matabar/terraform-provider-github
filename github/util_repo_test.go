package github

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// newSequenceMockOwner returns an Owner named "owner" whose client talks to a
// mock API that expects exactly the requests in responses, in that order, and
// answers each with its response. It checks the method and the URI of each
// request, and its body and headers where ExpectedBody, CheckBody and
// ExpectedHeaders are set. A request out of order, or a response left unused
// when the test ends, fails the test.
func newSequenceMockOwner(t *testing.T, responses []*mockResponse) *Owner {
	t.Helper()

	var (
		mu  sync.Mutex
		got []string
	)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("failed to read request body: %v", err)
		}

		mu.Lock()
		i := len(got)
		got = append(got, r.Method+" "+r.RequestURI)
		mu.Unlock()

		if i >= len(responses) {
			t.Errorf("unexpected request %d: %s %s", i+1, r.Method, r.RequestURI)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		want := responses[i]
		if r.RequestURI != want.ExpectedUri || (want.ExpectedMethod != "" && r.Method != want.ExpectedMethod) {
			t.Errorf("request %d = %s %s, want %s %s", i+1, r.Method, r.RequestURI, want.ExpectedMethod, want.ExpectedUri)
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		if len(want.ExpectedBody) > 0 && strings.TrimSpace(string(body)) != strings.TrimSpace(string(want.ExpectedBody)) {
			t.Errorf("request %d body = %s, want %s", i+1, body, want.ExpectedBody)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if want.CheckBody != nil {
			if err := want.CheckBody(body); err != nil {
				t.Errorf("request %d body: %v", i+1, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		for k, v := range want.ExpectedHeaders {
			if h := r.Header.Get(k); h != v {
				t.Errorf("request %d header %s = %q, want %q", i+1, k, h, v)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(want.StatusCode)
		_, _ = fmt.Fprintln(w, want.ResponseBody)
	}))

	t.Cleanup(func() {
		ts.Close()

		mu.Lock()
		defer mu.Unlock()
		if len(got) < len(responses) {
			var missing []string
			for _, r := range responses[len(got):] {
				missing = append(missing, r.ExpectedMethod+" "+r.ExpectedUri)
			}
			t.Errorf("requests not made: %v (made: %v)", missing, got)
		}
	})

	return &Owner{name: "owner", v3client: mustCreateTestGitHubClient(t, ts.URL)}
}

// TestRepositoryMoveUpdate plans and applies a change of the repository
// argument of every resource that uses diffRepositoryMove, from "old-repo"
// to "new-repo", against a mock API. It checks the API calls and their order
// and the resulting state: a rename only updates the object and the state,
// and a move creates the object in the new repository before it deletes it
// from the old one, so a failure never loses it. Each resource supplies its
// own requests for each step in repositoryMoveTestResources.
func TestRepositoryMoveUpdate(t *testing.T) {
	t.Parallel()

	repoResponse := func(name string, id int) *mockResponse {
		return &mockResponse{ExpectedUri: "/repos/owner/" + name, ExpectedMethod: "GET", StatusCode: http.StatusOK, ResponseBody: fmt.Sprintf(`{"id": %d, "name": %q}`, id, name)}
	}
	notFound := func(name string) *mockResponse {
		return &mockResponse{ExpectedUri: "/repos/owner/" + name, ExpectedMethod: "GET", StatusCode: http.StatusNotFound, ResponseBody: `{"message": "Not Found"}`}
	}

	type step int
	const (
		stepUpdate step = iota
		stepCreate
		stepRead
		stepRemove
	)

	cases := []struct {
		name string
		// repositoryID is the repository_id in the prior state ("" leaves
		// it out).
		repositoryID string
		// lookups are the responses to the plan-time and update-time
		// repository lookups.
		lookups []*mockResponse
		steps   []step
		// createStatus and removeStatus answer the create and the delete;
		// createErrBody and removeErrBody are their bodies on an error
		// status (the resource entry gives the success bodies).
		createStatus  int
		createErrBody string
		removeStatus  int
		removeErrBody string
		// wantRepository is the repository of the state and of its ID after
		// the update, and wantMoved is set when the ID is the one of a move.
		wantRepository   string
		wantMoved        bool
		wantRepositoryID string
		wantUpdated      bool
		wantErr          bool
	}{
		{
			name:             "rename_updates_in_place",
			repositoryID:     "42",
			lookups:          []*mockResponse{repoResponse("new-repo", 42), repoResponse("new-repo", 42)},
			steps:            []step{stepUpdate},
			wantRepository:   "new-repo",
			wantRepositoryID: "42",
			wantUpdated:      true,
		},
		{
			name:             "other_repository_moves",
			repositoryID:     "42",
			lookups:          []*mockResponse{repoResponse("new-repo", 43), repoResponse("new-repo", 43)},
			steps:            []step{stepCreate, stepRemove, stepRead},
			createStatus:     http.StatusCreated,
			removeStatus:     http.StatusNoContent,
			wantRepository:   "new-repo",
			wantMoved:        true,
			wantRepositoryID: "43",
			wantUpdated:      true,
		},
		{
			name:             "repository_created_in_same_apply_moves",
			repositoryID:     "42",
			lookups:          []*mockResponse{notFound("new-repo"), repoResponse("new-repo", 43)},
			steps:            []step{stepCreate, stepRemove, stepRead},
			createStatus:     http.StatusCreated,
			removeStatus:     http.StatusNoContent,
			wantRepository:   "new-repo",
			wantMoved:        true,
			wantRepositoryID: "43",
			wantUpdated:      true,
		},
		{
			name:             "renamed_in_same_apply_updates_in_place",
			repositoryID:     "42",
			lookups:          []*mockResponse{notFound("new-repo"), repoResponse("new-repo", 42)},
			steps:            []step{stepUpdate},
			wantRepository:   "new-repo",
			wantRepositoryID: "42",
			wantUpdated:      true,
		},
		{
			// The old name of a renamed repository redirects to it.
			name:             "rename_without_repository_id_updates_in_place",
			lookups:          []*mockResponse{repoResponse("new-repo", 42), repoResponse("old-repo", 42)},
			steps:            []step{stepUpdate},
			wantRepository:   "new-repo",
			wantRepositoryID: "42",
			wantUpdated:      true,
		},
		{
			name:             "move_without_repository_id_moves",
			lookups:          []*mockResponse{repoResponse("new-repo", 43), notFound("old-repo")},
			steps:            []step{stepCreate, stepRemove, stepRead},
			createStatus:     http.StatusCreated,
			removeStatus:     http.StatusNoContent,
			wantRepository:   "new-repo",
			wantMoved:        true,
			wantRepositoryID: "43",
			wantUpdated:      true,
		},
		{
			name:             "old_repository_gone_moves",
			repositoryID:     "42",
			lookups:          []*mockResponse{repoResponse("new-repo", 43), repoResponse("new-repo", 43)},
			steps:            []step{stepCreate, stepRemove, stepRead},
			createStatus:     http.StatusCreated,
			removeStatus:     http.StatusNotFound,
			removeErrBody:    `{"message": "Not Found"}`,
			wantRepository:   "new-repo",
			wantMoved:        true,
			wantRepositoryID: "43",
			wantUpdated:      true,
		},
		{
			name:             "old_repository_archived_moves",
			repositoryID:     "42",
			lookups:          []*mockResponse{repoResponse("new-repo", 43), repoResponse("new-repo", 43)},
			steps:            []step{stepCreate, stepRemove, stepRead},
			createStatus:     http.StatusCreated,
			removeStatus:     http.StatusForbidden,
			removeErrBody:    `{"message": "Repository was archived so is read-only."}`,
			wantRepository:   "new-repo",
			wantMoved:        true,
			wantRepositoryID: "43",
			wantUpdated:      true,
		},
		{
			name:             "create_error_keeps_prior_state",
			repositoryID:     "42",
			lookups:          []*mockResponse{repoResponse("new-repo", 43), repoResponse("new-repo", 43)},
			steps:            []step{stepCreate},
			createStatus:     http.StatusConflict,
			createErrBody:    `{"message": "Already exists"}`,
			wantRepository:   "old-repo",
			wantRepositoryID: "42",
			wantErr:          true,
		},
		{
			name:             "delete_error_keeps_new_state",
			repositoryID:     "42",
			lookups:          []*mockResponse{repoResponse("new-repo", 43), repoResponse("new-repo", 43)},
			steps:            []step{stepCreate, stepRemove},
			createStatus:     http.StatusCreated,
			removeStatus:     http.StatusForbidden,
			removeErrBody:    `{"message": "Forbidden"}`,
			wantRepository:   "new-repo",
			wantMoved:        true,
			wantRepositoryID: "43",
			wantErr:          true,
		},
		{
			name:         "lookup_error_keeps_prior_state",
			repositoryID: "42",
			lookups: []*mockResponse{
				repoResponse("new-repo", 43),
				{ExpectedUri: "/repos/owner/new-repo", ExpectedMethod: "GET", StatusCode: http.StatusForbidden, ResponseBody: `{"message": "Forbidden"}`},
			},
			wantRepository:   "old-repo",
			wantRepositoryID: "42",
			wantErr:          true,
		},
		{
			name: "old_name_lookup_error_without_repository_id_keeps_prior_state",
			lookups: []*mockResponse{
				repoResponse("new-repo", 43),
				{ExpectedUri: "/repos/owner/old-repo", ExpectedMethod: "GET", StatusCode: http.StatusForbidden, ResponseBody: `{"message": "Forbidden"}`},
			},
			wantRepository:   "old-repo",
			wantRepositoryID: "",
			wantErr:          true,
		},
	}

	for _, rt := range repositoryMoveTestResources {
		for _, tc := range cases {
			t.Run(rt.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()

				// The plan looks up the new name only when the state has a
				// repository_id; without one, the update looks up the new
				// name and then the old one, so lookups holds those two.
				responses := slices.Clone(tc.lookups)
				for _, s := range tc.steps {
					switch s {
					case stepUpdate:
						responses = append(responses, rt.update("new-repo")...)
					case stepCreate:
						responses = append(responses, rt.create("new-repo", tc.createStatus, tc.createErrBody)...)
					case stepRead:
						responses = append(responses, rt.read("new-repo")...)
					case stepRemove:
						remove := rt.remove("old-repo", tc.removeStatus, tc.removeErrBody)
						if len(remove) == 0 && (tc.removeStatus < 200 || tc.removeStatus >= 300) {
							t.Skip("the resource deletes nothing from the old repository")
						}
						responses = append(responses, remove...)
					}
				}

				meta := newSequenceMockOwner(t, responses)
				r := rt.res()
				state, config := rt.planInputs(t, tc.repositoryID, cty.StringVal("new-repo"))

				diff, err := r.SimpleDiff(t.Context(), state, config, meta)
				if err != nil {
					t.Fatalf("unexpected plan error: %v", err)
				}
				if diff.RequiresNew() {
					t.Fatalf("plan requires a new resource, want an update: %v", diff.Attributes)
				}

				got, diags := r.Apply(t.Context(), state, diff, meta)
				if tc.wantErr != diags.HasError() {
					t.Fatalf("apply error = %v, want error %t", diags, tc.wantErr)
				}
				if got == nil {
					t.Fatal("apply returned no state")
				}

				if v := got.Attributes["repository"]; v != tc.wantRepository {
					t.Errorf("repository = %q, want %q", v, tc.wantRepository)
				}
				if want := rt.id(tc.wantRepository, tc.wantMoved); got.ID != want {
					t.Errorf("id = %q, want %q", got.ID, want)
				}
				if v := got.Attributes["repository_id"]; v != tc.wantRepositoryID {
					t.Errorf("repository_id = %q, want %q", v, tc.wantRepositoryID)
				}
				if tc.wantUpdated {
					want := maps.Clone(rt.afterUpdate)
					if tc.wantMoved {
						maps.Copy(want, rt.afterMove)
					}
					for k, w := range want {
						if v := got.Attributes[k]; v != w {
							t.Errorf("%s = %q, want %q", k, v, w)
						}
					}
				}
			})
		}
	}
}

// TestMoveRepositoryResourceIDs checks that moveRepositoryResource sets the
// resource ID that create returns, and passes remove the resource ID from
// before the move, so a resource whose ID comes from the create response
// deletes the old object and never the new one.
func TestMoveRepositoryResourceIDs(t *testing.T) {
	t.Parallel()

	d := schema.TestResourceDataRaw(t, resourceGithubActionsVariable().Schema, map[string]any{})
	d.SetId("old-id")

	change := repositoryChange{oldName: "old-repo", newName: "new-repo", newID: 43, moved: true}

	var gotRemove []string
	create := func(_ context.Context, repo string) (string, error) {
		if repo != "new-repo" {
			t.Errorf("create repo = %q, want %q", repo, "new-repo")
		}
		return "new-id", nil
	}
	remove := func(_ context.Context, repo, oldID string) error {
		gotRemove = []string{repo, oldID}
		return nil
	}

	if err := moveRepositoryResource(t.Context(), d, &Owner{name: "owner"}, change, create, remove); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if want := []string{"old-repo", "old-id"}; !slices.Equal(gotRemove, want) {
		t.Errorf("remove got %v, want %v", gotRemove, want)
	}
	if d.Id() != "new-id" {
		t.Errorf("id = %q, want %q", d.Id(), "new-id")
	}
	if v, _ := d.Get("repository_id").(int); v != 43 {
		t.Errorf("repository_id = %d, want 43", v)
	}
}

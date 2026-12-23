package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brotherlogic/devcontainer-manager/internal/eurorack"
	"github.com/brotherlogic/devcontainer-manager/proto"
	srvPkg "github.com/brotherlogic/devcontainer-manager/server"
	"github.com/google/go-github/v50/github"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestMain(m *testing.M) {
	// Prevent unit tests from accidentally calling the live GitHub API or executing
	// real external commands (gh, devpod, docker) when a test omits a mock.
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("gitHubClientProvider not mocked in test")
	}
	commandRunner = func(name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("commandRunner not mocked in test: %s %v", name, args)
	}
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("commandRunnerWithEnv not mocked in test: %s %v", name, args)
	}
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		return time.Time{}, fmt.Errorf("fetchRepoPushedAtProvider not mocked in test: %s", repo)
	}
	eurorackPowerControllerProvider = func(cfg *config) eurorack.PowerController {
		return &unmockedEurorackPowerController{}
	}
	eurorackHardwareProbeProvider = func(cfg *config) eurorack.HardwareProbe {
		return &unmockedEurorackHardwareProbe{}
	}
	eurorackResolveAudioGIDProvider = func() (string, error) {
		return "", fmt.Errorf("eurorackResolveAudioGIDProvider not mocked in test")
	}
	eurorackLookPathProvider = func(file string) (string, error) {
		return "", fmt.Errorf("eurorackLookPathProvider not mocked in test: %s", file)
	}
	eurorackPrepareWrapperProvider = func(realDockerPath, audioGID string) (string, func(), error) {
		return "", nil, fmt.Errorf("eurorackPrepareWrapperProvider not mocked in test: %s %s", realDockerPath, audioGID)
	}
	os.Exit(m.Run())
}

type unmockedEurorackPowerController struct{}

func (u *unmockedEurorackPowerController) TurnOn(ctx context.Context) error {
	return fmt.Errorf("eurorackPowerControllerProvider not mocked in test (TurnOn)")
}

func (u *unmockedEurorackPowerController) TurnOff(ctx context.Context) error {
	return fmt.Errorf("eurorackPowerControllerProvider not mocked in test (TurnOff)")
}

type unmockedEurorackHardwareProbe struct{}

func (u *unmockedEurorackHardwareProbe) WaitForUSBMIDIOut(ctx context.Context) (string, error) {
	return "", fmt.Errorf("eurorackHardwareProbeProvider not mocked in test (WaitForUSBMIDIOut)")
}

func (u *unmockedEurorackHardwareProbe) CheckAudioInput(ctx context.Context) (string, error) {
	return "", fmt.Errorf("eurorackHardwareProbeProvider not mocked in test (CheckAudioInput)")
}

func TestDefaultTestIsolation_NoLiveGitHubOrExternalCommands(t *testing.T) {
	client, err := gitHubClientProvider()
	if client != nil || err == nil {
		t.Fatalf("expected default test gitHubClientProvider to return (nil, error), got (%v, %v)", client, err)
	}
	if _, err := commandRunner("gh", "issue", "create", "--title", "should-not-run"); err == nil {
		t.Fatalf("expected default test commandRunner to return an error")
	}
	if _, err := commandRunnerWithEnv([]string{"FOO=bar"}, "gh", "issue", "create", "--title", "should-not-run"); err == nil {
		t.Fatalf("expected default test commandRunnerWithEnv to return an error")
	}
	if ts, err := fetchRepoPushedAtProvider("owner/repo"); !ts.IsZero() || err == nil {
		t.Fatalf("expected default test fetchRepoPushedAtProvider to return (zero time, error), got (%v, %v)", ts, err)
	}
}

func TestParseFlags_Defaults(t *testing.T) {
	cfg, err := parseFlags([]string{})
	if err != nil {
		t.Fatalf("unexpected error parsing flags: %v", err)
	}

	if cfg.once != false {
		t.Errorf("expected once to be false, got %v", cfg.once)
	}

	if cfg.containerList != "container.list.template" {
		t.Errorf("expected containerList to be 'container.list.template', got %s", cfg.containerList)
	}

	if cfg.maxIssueContainers != 5 {
		t.Errorf("expected maxIssueContainers to be 5, got %d", cfg.maxIssueContainers)
	}

	if cfg.maxConcurrency != 10 {
		t.Errorf("expected maxConcurrency to be 10, got %d", cfg.maxConcurrency)
	}
}

func TestParseFlags_ExplicitValue(t *testing.T) {
	cfg, err := parseFlags([]string{"-max_issue_containers", "10", "-once", "-container_list", "custom.list", "-max-concurrency", "15"})
	if err != nil {
		t.Fatalf("unexpected error parsing flags: %v", err)
	}

	if cfg.once != true {
		t.Errorf("expected once to be true, got %v", cfg.once)
	}

	if cfg.containerList != "custom.list" {
		t.Errorf("expected containerList to be 'custom.list', got %s", cfg.containerList)
	}

	if cfg.maxIssueContainers != 10 {
		t.Errorf("expected maxIssueContainers to be 10, got %d", cfg.maxIssueContainers)
	}

	if cfg.maxConcurrency != 15 {
		t.Errorf("expected maxConcurrency to be 15, got %d", cfg.maxConcurrency)
	}
}

func TestParseFlags_InvalidValue(t *testing.T) {
	_, err := parseFlags([]string{"-max_issue_containers", "invalid_int"})
	if err == nil {
		t.Error("expected error parsing invalid max_issue_containers flag, got nil")
	}
}

func TestParseFlags_MaxConcurrencyInvalidValue(t *testing.T) {
	_, err := parseFlags([]string{"-max-concurrency", "invalid_int"})
	if err == nil {
		t.Error("expected error parsing invalid max-concurrency flag, got nil")
	}
}

func TestDeriveFeatureSlug(t *testing.T) {
	slug, err := deriveFeatureSlug("My Awesome Feature Title")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedSlug := "my_awesome_feature"
	if slug != expectedSlug {
		t.Errorf("expected slug %q, got %q", expectedSlug, slug)
	}
}

func TestEnsureIssueBranchExists_AlreadyExists(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Mock endpoint for checking if target branch exists
	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/feature/my-branch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("expected GET request, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/feature/my-branch", "object": {"sha": "existing_sha"}}`)
	})

	err := ensureIssueBranchExists(context.Background(), client, "test-owner", "test-repo", "feature/my-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestEnsureIssueBranchExists_DoesNotExist_CreatesIt(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// 1. Mock checking target branch exists (should return 404)
	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/feature/my-branch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message": "Not Found"}`)
	})

	// 2. Mock fetching repository (returns default branch "main")
	mux.HandleFunc("/repos/test-owner/test-repo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"default_branch": "main"}`)
	})

	// 3. Mock fetching default branch reference (returns latest SHA)
	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/main", "object": {"sha": "latest_commit_sha_123"}}`)
	})

	// 4. Mock creating new branch reference (returns 201 Created)
	mux.HandleFunc("/repos/test-owner/test-repo/git/refs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("expected POST request, got %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"ref": "refs/heads/feature/my-branch", "object": {"sha": "latest_commit_sha_123"}}`)
	})

	err := ensureIssueBranchExists(context.Background(), client, "test-owner", "test-repo", "feature/my-branch")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRun_ScanAndLaunchIssueContainer(t *testing.T) {
	// Create a temporary container list file
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock HTTP server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject getGitHubClient provider
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Override polling times for test speed
	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Return list containing only the standard container (not the issue container)
			return []byte(`[{"id": "test-repo"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\n"), nil
		}
		return []byte("success"), nil
	}

	// Setup GitHub API mock responses
	// 1. Fetching open issues
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("Mock GitHub API: GET /repos/test-owner/test-repo/issues called")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[
			{
				"number": 42,
				"title": "My Awesome Feature",
				"labels": [{"name": "seraphine-feature"}],
				"assignees": [{"login": "user1"}],
				"created_at": "2023-01-01T00:00:00Z"
			}
		]`)
	})

	var latencyCommentPosted bool
	mux.HandleFunc("/repos/test-owner/test-repo/issues/42/comments", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("Mock GitHub API: %s %s called", r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		} else if r.Method == http.MethodPost {
			latencyCommentPosted = true
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{}`)
		}
	})

	var currentLabels = map[string]bool{
		"seraphine-feature": true,
	}
	var labelUpdates []string
	var labelDeletes []string
	mux.HandleFunc("/repos/test-owner/test-repo/issues/", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("Mock GitHub API (subtree): %s %s called", r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			var labelsJSON []string
			for l := range currentLabels {
				labelsJSON = append(labelsJSON, fmt.Sprintf(`{"name": "%s"}`, l))
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"number": 42, "title": "My Awesome Feature", "labels": [%s]}`, strings.Join(labelsJSON, ","))
		} else if r.Method == http.MethodPost {
			var labels []string
			if err := json.NewDecoder(r.Body).Decode(&labels); err == nil {
				for _, l := range labels {
					currentLabels[l] = true
					labelUpdates = append(labelUpdates, l)
				}
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		} else if r.Method == http.MethodDelete {
			parts := strings.Split(r.URL.Path, "/")
			if len(parts) > 0 {
				label := parts[len(parts)-1]
				delete(currentLabels, label)
				labelDeletes = append(labelDeletes, label)
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		}
	})

	// 2. Fetching target branch (returns 200 OK so ensureIssueBranchExists passes immediately)
	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/feature/my_awesome_feature_42", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("Mock GitHub API: GET /repos/test-owner/test-repo/git/ref/heads/feature/my_awesome_feature_42 called")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/feature/my_awesome_feature_42", "object": {"sha": "latest_sha"}}`)
	})

	// 3. Mock get repo composite SHA (bypass to keep test simple, returning 404/not found or composite SHA)
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("Mock GitHub API: GET /repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json called")
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		t.Logf("Mock GitHub API: GET /repos/test-owner/test-repo/contents/devcontainer.json called")
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that devpod up was called with the correct parameters
	var devpodUpCalled bool
	var foundSendKeys bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "up" {
			devpodUpCalled = true
			expectedURL := "git@github.com:test-owner/test-repo@feature/my_awesome_feature_42"
			if cmd[2] != expectedURL {
				t.Errorf("expected URL %q, got %q", expectedURL, cmd[2])
			}
			if cmd[3] != "--id" || cmd[4] != "test-repo-42" {
				t.Errorf("expected --id test-repo-42, got %v", cmd[3:])
			}
		}
		if cmd[0] == devpodExe && cmd[1] == "ssh" && cmd[2] == "test-repo-42" && cmd[3] == "--command" {
			cmdStr := cmd[4]
			if strings.Contains(cmdStr, "send-keys") && strings.Contains(cmdStr, "Take a look at the status of issue #42") {
				foundSendKeys = true
			}
		}
	}

	if !devpodUpCalled {
		t.Error("expected devpod up command to be called for issue 42, but it was not")
	}
	if !foundSendKeys {
		t.Error("expected default issue startup command to be injected, but it was not")
	}

	// Verify label transitions
	var foundCreatingUpdate, foundReadyUpdate bool
	for _, l := range labelUpdates {
		if l == "container-creating" {
			foundCreatingUpdate = true
		}
		if l == "container-ready" {
			foundReadyUpdate = true
		}
	}
	if !foundCreatingUpdate {
		t.Errorf("expected 'container-creating' label to be added, but updates were: %v", labelUpdates)
	}
	if !foundReadyUpdate {
		t.Errorf("expected 'container-ready' label to be added, but updates were: %v", labelUpdates)
	}

	var foundCreatingDelete bool
	for _, l := range labelDeletes {
		if l == "container-creating" {
			foundCreatingDelete = true
		}
	}
	if !foundCreatingDelete {
		t.Errorf("expected 'container-creating' label to be deleted during ready transition, but deletes were: %v", labelDeletes)
	}

	if !latencyCommentPosted {
		t.Errorf("expected latency comment to be posted upon successful provisioning, but it was not")
	}

	// Verify ManagerService.List and proto.DevcontainerConfig
	mgrServer := srvPkg.NewServer(globalCache, nil)
	listResp, listErr := mgrServer.List(context.Background(), &proto.ListRequest{})
	if listErr != nil {
		t.Fatalf("unexpected error calling List: %v", listErr)
	}

	var foundIssueContainer bool
	for _, cfg := range listResp.Configs {
		if cfg.Id == "test-repo-42" {
			foundIssueContainer = true
			if cfg.State != proto.State_DCM_READY {
				t.Errorf("expected state DCM_READY, got %v", cfg.State)
			}
			if cfg.Request == nil {
				t.Errorf("expected request to be populated")
			} else if cfg.Request.Identifier == nil {
				t.Errorf("expected request identifier to be populated")
			} else {
				if issueId, ok := cfg.Request.Identifier.Id.(*proto.Identifier_IssueNumber); ok {
					if issueId.IssueNumber != 42 {
						t.Errorf("expected issue number 42, got %d", issueId.IssueNumber)
					}
				} else {
					t.Errorf("expected identifier to be IssueNumber, got %T", cfg.Request.Identifier.Id)
				}
			}
		}
	}
	if !foundIssueContainer {
		t.Error("expected test-repo-42 in ManagerService.List response")
	}
}

func TestRun_SkipLaunchIfAlreadyActive(t *testing.T) {
	// Create a temporary container list file
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock HTTP server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject getGitHubClient provider
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == "devpod" && len(args) > 0 && args[0] == "list" {
			// Return list containing both standard and issue containers running
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-42"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-42|sh.loft.devpod.workspace.id=test-repo-42\n"), nil
		}
		return []byte("success"), nil
	}

	// Setup GitHub API mock responses
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[
			{
				"number": 42,
				"title": "My Awesome Feature",
				"labels": [{"name": "seraphine-feature"}],
				"assignees": [{"login": "user1"}]
			}
		]`)
	})

	// Bypasses for repository content
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that devpod up was NOT called for issue 42
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "up" {
			if len(cmd) > 4 && cmd[4] == "test-repo-42" {
				t.Errorf("did not expect devpod up to be called for issue 42, but it was")
			}
		}
	}
}

func TestRun_HibernationOfOldestContainers(t *testing.T) {
	// Create a temporary container list file
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock HTTP server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject getGitHubClient provider
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Return list containing standard container and 3 running issue containers
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-1"}, {"id": "test-repo-2"}, {"id": "test-repo-3"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-1|sh.loft.devpod.workspace.id=test-repo-1\ntest-repo-2|sh.loft.devpod.workspace.id=test-repo-2\ntest-repo-3|sh.loft.devpod.workspace.id=test-repo-3\n"), nil
		}
		return []byte("success"), nil
	}

	// Mock GitHub API responses for get issue details
	mux.HandleFunc("/repos/test-owner/test-repo/issues/1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 1, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "seraphine"}], "assignees": [{"login": "user1"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 2, "state": "open", "updated_at": "2026-05-31T13:00:00Z", "labels": [{"name": "seraphine"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/3", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 3, "state": "open", "updated_at": "2026-05-31T14:00:00Z", "labels": [{"name": "seraphine"}]}`)
	})

	// Bypasses for repository content
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	var addedLabels []string
	mux.HandleFunc("/repos/test-owner/test-repo/issues/1/labels", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var labels []string
			json.NewDecoder(r.Body).Decode(&labels)
			addedLabels = append(addedLabels, labels...)
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		}
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/1/labels/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
		}
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 2,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that devpod stop was called on the oldest running container (issue 1)
	var stopCommandCalledForIssue1 bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "stop" && cmd[2] == "test-repo-1" {
			stopCommandCalledForIssue1 = true
		}
	}

	if !stopCommandCalledForIssue1 {
		t.Error("expected devpod stop to be called for the oldest container (issue 1) to satisfy hibernation limits, but it was not")
	}

	var hasContainerAsleep bool
	for _, l := range addedLabels {
		if l == "container-asleep" {
			hasContainerAsleep = true
			break
		}
	}
	if !hasContainerAsleep {
		t.Errorf("expected label 'container-asleep' to be added for hibernated issue 1, got added labels: %v", addedLabels)
	}
}

func TestRun_CleanupOfClosedOrUnlabeledContainers(t *testing.T) {
	// Create a temporary container list file
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock HTTP server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject getGitHubClient provider
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Return list containing standard container and 1 running issue container (issue 4)
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-4"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-4|sh.loft.devpod.workspace.id=test-repo-4\n"), nil
		}
		return []byte("success"), nil
	}

	// Mock GitHub API responses: Issue 4 is closed
	mux.HandleFunc("/repos/test-owner/test-repo/issues/4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 4, "state": "closed", "updated_at": "2026-05-31T12:00:00Z", "labels": []}`)
	})

	// Bypasses for repository content
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that devpod stop and devpod delete were called on container 4
	var stopCommandCalled bool
	var deleteCommandCalled bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "stop" && cmd[2] == "test-repo-4" {
			stopCommandCalled = true
		}
		if cmd[0] == devpodExe && cmd[1] == "delete" && cmd[2] == "test-repo-4" {
			deleteCommandCalled = true
		}
	}

	if !stopCommandCalled {
		t.Error("expected devpod stop to be called for closed issue 4 container during cleanup, but it was not")
	}
	if !deleteCommandCalled {
		t.Error("expected devpod delete to be called for closed issue 4 container during cleanup, but it was not")
	}
}

func TestParseFlags_StartupCommand(t *testing.T) {
	cfg, err := parseFlags([]string{"-startup_command", "echo 'hello'"})
	if err != nil {
		t.Fatalf("unexpected error parsing flags: %v", err)
	}

	if cfg.startupCommand != "echo 'hello'" {
		t.Errorf("expected startupCommand to be 'echo \\'hello\\'', got %s", cfg.startupCommand)
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"hello", "'hello'"},
		{"hello world", "'hello world'"},
		{"hello 'world'", "'hello '\\''world'\\'''"},
	}

	for _, tc := range tests {
		got := shellQuote(tc.input)
		if got != tc.expected {
			t.Errorf("shellQuote(%q) = %q, expected %q", tc.input, got, tc.expected)
		}
	}
}

func TestRun_InjectStartupCommand(t *testing.T) {
	// Override polling times for test speed
	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var hasSessionAttempts int
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Container is not running initially
			return []byte("[]"), nil
		}
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			cmdStr := args[3]
			if strings.Contains(cmdStr, "has-session") {
				hasSessionAttempts++
				if hasSessionAttempts < 2 {
					// Fail first attempt to test polling retry
					return []byte("no session"), fmt.Errorf("session not ready")
				}
				// Succeed on second attempt
				return []byte("session exists"), nil
			}
		}
		return []byte("success"), nil
	}

	// Disable GitHub Client to bypass GH calls
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no gh client in this test")
	}

	cfg := &config{
		once:           true,
		containerList:  tmpFile.Name(),
		startupCommand: "echo 'hello'",
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify the captured commands
	var foundUp bool
	var foundHasSession bool
	var foundSendKeys bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "up" {
			foundUp = true
		}
		if cmd[0] == devpodExe && cmd[1] == "ssh" && cmd[2] == "test-repo" && cmd[3] == "--command" {
			cmdStr := cmd[4]
			if strings.Contains(cmdStr, "has-session") {
				foundHasSession = true
			}
			if strings.Contains(cmdStr, "send-keys") {
				foundSendKeys = true
				expectedSendKeys := "tmux send-keys -t test-repo 'echo '\\''hello'\\''' C-m"
				if cmdStr != expectedSendKeys {
					t.Errorf("expected send-keys command %q, got %q", expectedSendKeys, cmdStr)
				}
			}
		}
	}

	if !foundUp {
		t.Error("expected devpod up to be called")
	}
	if !foundHasSession {
		t.Error("expected tmux has-session to be polled")
	}
	if !foundSendKeys {
		t.Error("expected tmux send-keys to be called")
	}
	if hasSessionAttempts < 2 {
		t.Errorf("expected at least 2 attempts to check session, got %d", hasSessionAttempts)
	}
}

func TestRun_InjectStartupCommandTimeout(t *testing.T) {
	// Override polling times for test speed
	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 10 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Container is not running initially
			return []byte("[]"), nil
		}
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			cmdStr := args[3]
			if strings.Contains(cmdStr, "has-session") {
				// Always fail to force a timeout
				return []byte("no session"), fmt.Errorf("session not ready")
			}
		}
		return []byte("success"), nil
	}

	// Disable GitHub Client to bypass GH calls
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no gh client in this test")
	}

	cfg := &config{
		once:           true,
		containerList:  tmpFile.Name(),
		startupCommand: "echo 'hello'",
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that send-keys was NOT called
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "ssh" && cmd[2] == "test-repo" && cmd[3] == "--command" {
			cmdStr := cmd[4]
			if strings.Contains(cmdStr, "send-keys") {
				t.Error("did not expect send-keys to be called when polling times out")
			}
		}
	}
}

func TestRun_ScanAndLaunchIssueContainer_Failure(t *testing.T) {
	// Create a temporary container list file
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Mock HTTP server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject getGitHubClient provider
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Mock commandRunner - make devpod up fail
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			return []byte("failed to start container"), fmt.Errorf("up failed")
		}
		return []byte("success"), nil
	}

	// Mock agy command slug derivation

	// Setup GitHub API mock responses
	reportPostDone := make(chan struct{})
	var reportOnce sync.Once
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"number": 99}`)
			reportOnce.Do(func() { close(reportPostDone) })
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[
			{
				"number": 42,
				"title": "My Awesome Feature",
				"labels": [{"name": "seraphine-feature"}],
				"assignees": [{"login": "user1"}]
			}
		]`)
	})

	var currentLabels = map[string]bool{
		"seraphine-feature": true,
	}
	var labelUpdates []string
	var labelDeletes []string
	mux.HandleFunc("/repos/test-owner/test-repo/issues/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			var labelsJSON []string
			for l := range currentLabels {
				labelsJSON = append(labelsJSON, fmt.Sprintf(`{"name": "%s"}`, l))
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"number": 42, "title": "My Awesome Feature", "labels": [%s]}`, strings.Join(labelsJSON, ","))
		} else if r.Method == http.MethodPost {
			var labels []string
			if err := json.NewDecoder(r.Body).Decode(&labels); err == nil {
				for _, l := range labels {
					currentLabels[l] = true
					labelUpdates = append(labelUpdates, l)
				}
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		} else if r.Method == http.MethodDelete {
			parts := strings.Split(r.URL.Path, "/")
			if len(parts) > 0 {
				label := parts[len(parts)-1]
				delete(currentLabels, label)
				labelDeletes = append(labelDeletes, label)
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		}
	})

	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/feature/my_awesome_feature_42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/feature/my_awesome_feature_42", "object": {"sha": "latest_sha"}}`)
	})

	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Wait for the background reportStartupFailure goroutine to finish before deferred mock restores run.
	select {
	case <-reportPostDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reportStartupFailure")
	}

	// Verify label transitions
	var foundCreatingUpdate, foundFailedUpdate bool
	for _, l := range labelUpdates {
		if l == "container-creating" {
			foundCreatingUpdate = true
		}
		if l == "container-failed" {
			foundFailedUpdate = true
		}
	}
	if !foundCreatingUpdate {
		t.Errorf("expected 'container-creating' label update, got %v", labelUpdates)
	}
	if !foundFailedUpdate {
		t.Errorf("expected 'container-failed' label update, got %v", labelUpdates)
	}

	// Check if container-creating was deleted
	var foundCreatingDelete bool
	for _, l := range labelDeletes {
		if l == "container-creating" {
			foundCreatingDelete = true
		}
	}
	if !foundCreatingDelete {
		t.Errorf("expected 'container-creating' label to be deleted on failure transition, got %v", labelDeletes)
	}
}

func TestRun_RecreateIssueContainerOnHashChange(t *testing.T) {
	// Create a temporary container list file
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Override getConfigDir for test isolation
	originalGetConfigDir := getConfigDir
	tempDir := t.TempDir()
	getConfigDir = func() string {
		return tempDir
	}
	defer func() { getConfigDir = originalGetConfigDir }()

	// Write an initial tracked SHA for the issue container
	trackedSHAs := loadTrackedSHAs()
	containerID := "test-repo-42"
	trackedSHAs[containerID] = "devcontainer.json:old_sha_123"
	if err := saveTrackedSHAs(trackedSHAs); err != nil {
		t.Fatalf("failed to save mock tracked SHAs: %v", err)
	}

	// Mock HTTP server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject getGitHubClient provider
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Override polling times for speed
	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	// Mock agy command slug derivation

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Container is already running
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-42"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-42|sh.loft.devpod.workspace.id=test-repo-42\n"), nil
		}
		return []byte("success"), nil
	}

	// Setup GitHub API mock responses
	// 1. Issues list
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[
			{
				"number": 42,
				"title": "My Awesome Feature",
				"labels": [{"name": "seraphine-feature"}],
				"assignees": [{"login": "user1"}]
			}
		]`)
	})

	// 2. Issue detail (to keep it open and active, preventing cleanup)
	mux.HandleFunc("/repos/test-owner/test-repo/issues/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 42, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "seraphine"}], "assignees": [{"login": "user1"}]}`)
	})

	// 3. New devcontainer file contents to produce a NEW SHA (new_sha_456)
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		// Verify the requested reference contains the branch name we expect
		ref := r.URL.Query().Get("ref")
		if ref == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		expectedRef := "feature/my_awesome_feature_42"
		if ref != expectedRef {
			t.Errorf("expected ref parameter %q, got %q", expectedRef, ref)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"type": "file", "encoding": "base64", "content": "e30=", "sha": "new_sha_456"}`) // e30= is base64 for "{}"
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that the container was recreated (deleted and launched again)
	var deleted bool
	var recreated bool
	var foundSendKeys bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "delete" && cmd[2] == "test-repo-42" {
			deleted = true
		}
		if cmd[0] == devpodExe && cmd[1] == "up" {
			expectedURL := "git@github.com:test-owner/test-repo@feature/my_awesome_feature_42"
			if len(cmd) > 2 && cmd[2] == expectedURL && cmd[4] == "test-repo-42" {
				recreated = true
			}
		}
		if cmd[0] == devpodExe && cmd[1] == "ssh" && cmd[2] == "test-repo-42" && cmd[3] == "--command" {
			cmdStr := cmd[4]
			if strings.Contains(cmdStr, "send-keys") && strings.Contains(cmdStr, "Take a look at the status of issue #42") {
				foundSendKeys = true
			}
		}
	}

	if !deleted {
		t.Error("expected container test-repo-42 to be deleted before recreation, but it was not")
	}
	if !recreated {
		t.Error("expected container test-repo-42 to be recreated (up) with the issue branch, but it was not")
	}
	if !foundSendKeys {
		t.Error("expected dynamic issue startup command with issue #42 to be injected during recreation, but it was not")
	}

	// Verify that tracked SHA got updated in the file
	updatedTracked := loadTrackedSHAs()
	expectedTrackedSHA := "devcontainer.json:new_sha_456"
	if updatedTracked[containerID] != expectedTrackedSHA {
		t.Errorf("expected updated tracked SHA %q, got %q", expectedTrackedSHA, updatedTracked[containerID])
	}
}

func TestRenameDockerContainer_Success(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("container_id_123|devpod-temp-name|dev.containers.id=test-repo_42,some-other-label\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo_42", "uid": "test-repo_42"}]`), nil
		}
		return []byte("success"), nil
	}

	renameDockerContainer("test-repo_42")

	// Verify that docker rename was called with correct parameters
	var dockerRenameCalled bool
	for _, cmd := range capturedCommands {
		if cmd[0] == "docker" && cmd[1] == "rename" {
			dockerRenameCalled = true
			if cmd[2] != "container_id_123" {
				t.Errorf("expected source container ID 'container_id_123', got %q", cmd[2])
			}
			if cmd[3] != "test-repo_42" {
				t.Errorf("expected target container name 'test-repo_42', got %q", cmd[3])
			}
		}
	}

	if !dockerRenameCalled {
		t.Error("expected docker rename command to be called, but it was not")
	}
}

func TestRenameDockerContainer_AlreadyNamedCorrectly(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("container_id_123|test-repo_42|dev.containers.id=test-repo_42,some-other-label\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo_42", "uid": "test-repo_42"}]`), nil
		}
		return []byte("success"), nil
	}

	renameDockerContainer("test-repo_42")

	// Verify that docker rename was NOT called
	for _, cmd := range capturedCommands {
		if cmd[0] == "docker" && cmd[1] == "rename" {
			t.Error("expected docker rename command NOT to be called, but it was")
		}
	}
}

func TestReportStartupFailure_NoPreexistingIssue(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	var listCalled, createCalled bool

	// Mock both list and create
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			createCalled = true
			var req github.IssueRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("failed to decode request body: %v", err)
			}
			if req.GetTitle() != "Issue Container Startup Failed" {
				t.Errorf("expected title 'Issue Container Startup Failed', got %q", req.GetTitle())
			}
			if len(*req.Labels) != 1 || (*req.Labels)[0] != "seraphine-bug" {
				t.Errorf("expected labels ['seraphine-bug'], got %v", req.Labels)
			}
			body := req.GetBody()
			if !strings.Contains(body, "feature/my-branch_42") {
				t.Errorf("expected body to contain branch, got %q", body)
			}
			if !strings.Contains(body, "#42") {
				t.Errorf("expected body to contain original issue ref, got %q", body)
			}
			if !strings.Contains(body, "some startup error") {
				t.Errorf("expected body to contain startup error, got %q", body)
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"number": 99}`)
			return
		}
		listCalled = true
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[{"number": 1, "title": "Some other issue", "state": "open"}]`)
	})

	reportStartupFailure(context.Background(), client, "test-owner", "test-repo", "feature/my-branch_42", 42, fmt.Errorf("some startup error"), "some log output")

	if !listCalled {
		t.Error("expected list issues to be called")
	}
	if !createCalled {
		t.Error("expected create issue to be called")
	}
}

func TestReportStartupFailure_PreexistingIssueExists(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	var listCalled, createCalled bool

	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			createCalled = true
			w.WriteHeader(http.StatusCreated)
			return
		}
		listCalled = true
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[{"number": 99, "title": "Issue Container Startup Failed", "state": "open"}]`)
	})

	reportStartupFailure(context.Background(), client, "test-owner", "test-repo", "feature/my-branch_42", 42, fmt.Errorf("some startup error"), "some log output")

	if !listCalled {
		t.Error("expected list issues to be called")
	}
	if createCalled {
		t.Error("expected create issue NOT to be called since one already exists")
	}
}

func TestLogWithPrefixAndCommandRunner(t *testing.T) {
	// 1. Test logWithPrefix
	var buf bytes.Buffer
	originalOutput := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(originalOutput)

	logWithPrefix("test-owner/test-repo", "hello %s", "world")
	logStr := buf.String()
	if !strings.Contains(logStr, "[test-owner/test-repo] hello world") {
		t.Errorf("expected log to contain '[test-owner/test-repo] hello world', got %q", logStr)
	}

	// 2. Test commandRunner prefixing/splitting output by line
	buf.Reset()
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("line1\nline2\n\nline3"), nil
	}

	out, err := runCommandWithLog("test-owner/test-repo", "some-cmd")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(out) != "line1\nline2\n\nline3" {
		t.Errorf("expected original output, got %q", string(out))
	}

	logStr = buf.String()
	expectedLines := []string{
		"[test-owner/test-repo] line1",
		"[test-owner/test-repo] line2",
		"[test-owner/test-repo] line3",
	}
	for _, expected := range expectedLines {
		if !strings.Contains(logStr, expected) {
			t.Errorf("expected log to contain %q, got %q", expected, logStr)
		}
	}
}

func TestWithGitHubRetry_SuccessAfterRetry(t *testing.T) {
	var callCount int
	err := withGitHubRetry(context.Background(), func() (*github.Response, error) {
		callCount++
		if callCount < 3 {
			resp := &github.Response{
				Response: &http.Response{
					StatusCode: http.StatusTooManyRequests,
				},
			}
			return resp, fmt.Errorf("rate limit exceeded")
		}
		resp := &github.Response{
			Response: &http.Response{
				StatusCode: http.StatusOK,
			},
		}
		return resp, nil
	})

	if err != nil {
		t.Fatalf("expected successful execution after retries, got error: %v", err)
	}
	if callCount != 3 {
		t.Errorf("expected 3 calls, got %d", callCount)
	}
}

func TestTrackedSHAsConcurrency(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "devcontainer-manager-test")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tempDir)

	oldGetConfigDir := getConfigDir
	getConfigDir = func() string {
		return tempDir
	}
	defer func() { getConfigDir = oldGetConfigDir }()

	trackedSHAs := loadTrackedSHAs()

	const goroutines = 10
	const iterations = 50

	var wg sync.WaitGroup
	wg.Add(goroutines * 2)

	for i := 0; i < goroutines; i++ {
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				repo := fmt.Sprintf("owner/repo-%d-%d", id, j)
				updateAndSaveRepoSHA(repo, "some-sha", trackedSHAs)
			}
		}(i)

		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				_ = loadTrackedSHAs()
			}
		}(i)
	}

	wg.Wait()
}

func TestRun_ConcurrencySemaphoreLimit(t *testing.T) {
	// Create a temporary container list file with 5 repositories
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	repos := []string{
		"owner/repo1",
		"owner/repo2",
		"owner/repo3",
		"owner/repo4",
		"owner/repo5",
	}
	for _, r := range repos {
		if _, err := tmpFile.WriteString(r + "\n"); err != nil {
			t.Fatalf("failed to write to temp file: %v", err)
		}
	}
	tmpFile.Close()

	// Use --max-concurrency = 2
	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxConcurrency:     2,
		maxIssueContainers: 5,
	}

	// Mock commandRunner with an artificial delay and trace concurrency
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var activeRuns int32
	var maxActiveRuns int32

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// devcontainers list: return empty so it tries to start all of them
			return []byte("[]"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			currentActive := atomic.AddInt32(&activeRuns, 1)
			defer atomic.AddInt32(&activeRuns, -1)

			// Store maximum active concurrency observed
			for {
				max := atomic.LoadInt32(&maxActiveRuns)
				if currentActive <= max {
					break
				}
				if atomic.CompareAndSwapInt32(&maxActiveRuns, max, currentActive) {
					break
				}
			}

			// Simulate container bring-up delay
			time.Sleep(50 * time.Millisecond)
			return []byte("success"), nil
		}
		return []byte("success"), nil
	}

	// Disable github client to avoid network calls and bypass issue scanning
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no gh client in this test")
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("run failed: %v", err)
	}

	observedMax := atomic.LoadInt32(&maxActiveRuns)
	if observedMax != 1 {
		t.Errorf("expected max serialized devpod CLI runs to be 1, but observed %d concurrent runs", observedMax)
	}
}

func TestListOpenIssuesProvider_Success(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	mockJSON := `[
		{
			"number": 169,
			"title": "Use gh tool to list open issues rather than pulling from http",
			"labels": [
				{"name": "container-ready"},
				{"name": "seraphine-bug"}
			]
		}
	]`

	var commandName string
	var commandArgs []string

	commandRunner = func(name string, args ...string) ([]byte, error) {
		commandName = name
		commandArgs = args
		return []byte(mockJSON), nil
	}

	issues, err := listOpenIssuesProvider(context.Background(), nil, "brotherlogic", "devcontainer-manager")
	if err != nil {
		t.Fatalf("listOpenIssuesProvider failed: %v", err)
	}

	if commandName != "gh" {
		t.Errorf("expected commandName 'gh', got '%s'", commandName)
	}

	expectedArgs := []string{"issue", "list", "-R", "brotherlogic/devcontainer-manager", "--state", "open", "--assignee", "*", "--limit", "300", "--json", "number,title,labels,assignees,body"}
	if len(commandArgs) != len(expectedArgs) {
		t.Fatalf("expected %d args, got %d", len(expectedArgs), len(commandArgs))
	}
	for i, v := range expectedArgs {
		if commandArgs[i] != v {
			t.Errorf("arg %d: expected '%s', got '%s'", i, v, commandArgs[i])
		}
	}

	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	if issues[0].GetNumber() != 169 {
		t.Errorf("expected issue number 169, got %d", issues[0].GetNumber())
	}
	if issues[0].GetTitle() != "Use gh tool to list open issues rather than pulling from http" {
		t.Errorf("unexpected title: %s", issues[0].GetTitle())
	}
	if len(issues[0].Labels) != 2 {
		t.Fatalf("expected 2 labels, got %d", len(issues[0].Labels))
	}
	if issues[0].Labels[0].GetName() != "container-ready" || issues[0].Labels[1].GetName() != "seraphine-bug" {
		t.Errorf("unexpected labels: %v", issues[0].Labels)
	}
}

func TestListOpenIssuesProvider_WithBody(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	mockJSON := `[
		{
			"number": 169,
			"title": "Use gh tool to list open issues rather than pulling from http",
			"body": "This is the body of the issue",
			"labels": [
				{"name": "container-ready"}
			]
		}
	]`

	var commandName string
	var commandArgs []string

	commandRunner = func(name string, args ...string) ([]byte, error) {
		commandName = name
		commandArgs = args
		return []byte(mockJSON), nil
	}

	issues, err := listOpenIssuesProvider(context.Background(), nil, "brotherlogic", "devcontainer-manager")
	if err != nil {
		t.Fatalf("listOpenIssuesProvider failed: %v", err)
	}

	if commandName != "gh" {
		t.Errorf("expected commandName 'gh', got '%s'", commandName)
	}

	expectedArgs := []string{"issue", "list", "-R", "brotherlogic/devcontainer-manager", "--state", "open", "--assignee", "*", "--limit", "300", "--json", "number,title,labels,assignees,body"}
	if len(commandArgs) != len(expectedArgs) {
		t.Fatalf("expected %d args, got %d", len(expectedArgs), len(commandArgs))
	}
	for i, v := range expectedArgs {
		if commandArgs[i] != v {
			t.Errorf("arg %d: expected '%s', got '%s'", i, v, commandArgs[i])
		}
	}

	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	if issues[0].GetBody() != "This is the body of the issue" {
		t.Errorf("expected body 'This is the body of the issue', got '%s'", issues[0].GetBody())
	}
}

func TestListOpenIssuesProvider_Fallback(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("gh command failed")
	}

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	var capturedState, capturedAssignee, capturedPerPage string
	mux.HandleFunc("/repos/brotherlogic/devcontainer-manager/issues", func(w http.ResponseWriter, r *http.Request) {
		capturedState = r.URL.Query().Get("state")
		capturedAssignee = r.URL.Query().Get("assignee")
		capturedPerPage = r.URL.Query().Get("per_page")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[
			{
				"number": 170,
				"title": "Fallback issue",
				"assignee": {"login": "brotherlogic-automation"}
			}
		]`)
	})

	issues, err := listOpenIssuesProvider(context.Background(), client, "brotherlogic", "devcontainer-manager")
	if err != nil {
		t.Fatalf("expected no error from fallback, got %v", err)
	}
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue, got %d", len(issues))
	}
	if issues[0].GetNumber() != 170 {
		t.Errorf("expected issue 170, got %d", issues[0].GetNumber())
	}
	if capturedState != "open" {
		t.Errorf("expected state 'open', got '%s'", capturedState)
	}
	if capturedAssignee != "*" {
		t.Errorf("expected assignee '*', got '%s'", capturedAssignee)
	}
	if capturedPerPage != "100" {
		t.Errorf("expected per_page '100', got '%s'", capturedPerPage)
	}
}


func TestPostLatencyComment_AlreadyExists(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	mux.HandleFunc("/repos/test-owner/test-repo/issues/1/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"body": "This has devcontainer-startup-latency info"}]`)
			return
		}
		if r.Method == "POST" {
			t.Errorf("expected no POST request")
		}
	})

	err := postLatencyComment(context.Background(), client, "test-owner", "test-repo", 1, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPostLatencyComment_CreatesNew(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	postCalled := false
	mux.HandleFunc("/repos/test-owner/test-repo/issues/1/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"body": "Other comment"}]`)
			return
		}
		if r.Method == "POST" {
			postCalled = true
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 123}`)
			return
		}
	})

	err := postLatencyComment(context.Background(), client, "test-owner", "test-repo", 1, time.Now().Add(-5*time.Minute))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !postCalled {
		t.Errorf("expected POST request to create comment")
	}
}

func TestRun_ScanAndLaunchIssueContainer_LatencyCommentExists(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\n"), nil
		}
		return []byte("success"), nil
	}

	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[
			{
				"number": 42,
				"title": "My Awesome Feature",
				"labels": [{"name": "seraphine-feature"}],
				"assignees": [{"login": "user1"}],
				"created_at": "2023-01-01T00:00:00Z"
			}
		]`)
	})

	var postCalled bool
	mux.HandleFunc("/repos/test-owner/test-repo/issues/42/comments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[{"body": "This has devcontainer-startup-latency info"}]`)
		} else if r.Method == http.MethodPost {
			postCalled = true
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{}`)
		}
	})

	mux.HandleFunc("/repos/test-owner/test-repo/issues/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"number": 42, "title": "My Awesome Feature", "labels": [{"name": "seraphine-feature"}]}`)
		} else {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		}
	})

	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/feature/my_awesome_feature_42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/feature/my_awesome_feature_42", "object": {"sha": "latest_sha"}}`)
	})

	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Wait a moment for background goroutine to complete
	time.Sleep(100 * time.Millisecond)

	if postCalled {
		t.Errorf("expected no POST request to create latency comment since one already existed")
	}
}

func TestRun_ScanAndLaunchIssueContainer_LatencyCommentError(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var devpodUpCalled bool
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			devpodUpCalled = true
		}
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\n"), nil
		}
		return []byte("success"), nil
	}

	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[
			{
				"number": 42,
				"title": "My Awesome Feature",
				"labels": [{"name": "seraphine-feature"}],
				"assignees": [{"login": "user1"}],
				"created_at": "2023-01-01T00:00:00Z"
			}
		]`)
	})

	mux.HandleFunc("/repos/test-owner/test-repo/issues/42/comments", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		} else if r.Method == http.MethodPost {
			// Simulate an error from GitHub API
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message": "Internal Server Error"}`)
		}
	})

	mux.HandleFunc("/repos/test-owner/test-repo/issues/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"number": 42, "title": "My Awesome Feature", "labels": [{"name": "seraphine-feature"}]}`)
		} else {
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `[]`)
		}
	})

	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/feature/my_awesome_feature_42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/feature/my_awesome_feature_42", "object": {"sha": "latest_sha"}}`)
	})

	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("expected run() to succeed despite API error, but got: %v", err)
	}

	// Wait a moment for background goroutine to complete
	time.Sleep(100 * time.Millisecond)

	if !devpodUpCalled {
		t.Errorf("expected container to be successfully launched (devpod up) despite API error")
	}
}

func TestListDevpodWorkspaces_WithWarnings(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		output := "06:45:43 warn Couldn't load workspace dcrouter: unexpected end of JSON input\n" +
			"06:45:43 warn Couldn't load workspace gemclust: unexpected end of JSON input\n" +
			"[\n" +
			"  {\n" +
			"    \"id\": \"devcontainer-manager\",\n" +
			"    \"uid\": \"12345\",\n" +
			"    \"source\": {\n" +
			"      \"gitRepository\": \"git@github.com:brotherlogic/devcontainer-manager\"\n" +
			"    }\n" +
			"  }\n" +
			"]"
		return []byte(output), nil
	}

	workspaces, err := listDevpodWorkspaces()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(workspaces) != 1 {
		t.Fatalf("expected 1 workspace, got %d", len(workspaces))
	}

	if workspaces[0].ID != "devcontainer-manager" {
		t.Errorf("expected ID devcontainer-manager, got %s", workspaces[0].ID)
	}
}

func TestListDevpodWorkspaces_SingleLineJSONWithWarnings(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		output := "06:45:43 warn [Some log output]\n" +
			"[{\"id\":\"devcontainer-manager\",\"uid\":\"12345\",\"source\":{\"gitRepository\":\"git@github.com:brotherlogic/devcontainer-manager\"}}]"
		return []byte(output), nil
	}

	workspaces, err := listDevpodWorkspaces()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(workspaces) != 1 {
		t.Fatalf("expected 1 workspace, got %d", len(workspaces))
	}

	if workspaces[0].ID != "devcontainer-manager" {
		t.Errorf("expected ID devcontainer-manager, got %s", workspaces[0].ID)
	}
}

func TestReportStartupFailure_LogTooLong(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	var createCalled bool

	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			createCalled = true
			var req github.IssueRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("failed to decode request body: %v", err)
			}
			
			body := req.GetBody()
			if len(body) > 66000 {
				t.Errorf("expected body to be truncated to <= 66000 characters, got %d", len(body))
			}
			if !strings.Contains(body, "[logs truncated due to size limit] ...") {
				t.Errorf("expected body to contain truncation message")
			}
			
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"number": 100}`)
			return
		}
		
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	longLog := strings.Repeat("a", 70000)
	reportStartupFailure(context.Background(), client, "test-owner", "test-repo", "feature/my-branch_42", 42, fmt.Errorf("startup err"), longLog)

	if !createCalled {
		t.Error("expected create issue to be called")
	}
}

func TestRun_ProcessManualUpRequestsInDcmReceivedState(t *testing.T) {
	// Create a temporary container list file with a dummy repo
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("# comment line\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	// Inject nil gitHubClientProvider to avoid listing issues or doing GitHub calls
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Return empty list of running containers initially
			return []byte(`[]`), nil
		}
		return []byte("success"), nil
	}

	// Put a DCM_RECEIVED container in globalCache
	manualConfigID := "test-repo-manual-branch"
	manualConfig := &proto.DevcontainerConfig{
		Id: manualConfigID,
		Request: &proto.UpRequest{
			Repo:   "brotherlogic/test-repo",
			Branch: "manual-branch",
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(manualConfigID, manualConfig)
	defer globalCache.Delete(manualConfigID)

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that devpod up was called with the correct parameters for the manual container
	var devpodUpCalled bool
	for _, cmd := range capturedCommands {
		if len(cmd) > 3 && cmd[0] == devpodExe && cmd[1] == "up" {
			// Expected args: "devpod", "up", "git@github.com:brotherlogic/test-repo@manual-branch", "--id", "brotherlogic/test-repo-manual-branch", "--ide", "none"
			if cmd[2] == "git@github.com:brotherlogic/test-repo@manual-branch" && cmd[4] == manualConfigID {
				devpodUpCalled = true
			}
		}
	}

	if !devpodUpCalled {
		t.Errorf("expected devpod up to be called for manual container, captured commands: %v", capturedCommands)
	}

	// Verify cache state transitioned to DCM_READY
	cached, ok := globalCache.Get(manualConfigID)
	if !ok {
		t.Fatalf("expected manual container to remain in cache")
	}
	if cached.State != proto.State_DCM_READY {
		t.Errorf("expected cache state to transition to DCM_READY, got %v", cached.State)
	}
}

func TestCreateIssueWithDeduplication(t *testing.T) {
	t.Run("NormalRepo_Success", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var createCalled bool
		var createdBody string
		var createdLabels []string

		mux.HandleFunc("/repos/dest-owner/dest-repo/issues", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				createCalled = true
				var req struct {
					Title  string   `json:"title"`
					Body   string   `json:"body"`
					Labels []string `json:"labels"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
					createdBody = req.Body
					createdLabels = req.Labels
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"number": 101}`)
				return
			}
		})

		// Mock listOpenIssuesProvider
		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			return []*github.Issue{}, nil
		}

		err := createIssueWithDeduplication(context.Background(), client, "dest-owner", "dest-repo", "target-owner", "target-repo", "my-branch", 123, fmt.Errorf("some error"), "my log")
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if !createCalled {
			t.Error("expected issue creation to be called")
		}
		if !strings.Contains(createdBody, "some error") {
			t.Errorf("expected body to contain error message, got: %s", createdBody)
		}
		if !strings.Contains(createdBody, "**Branch:** `my-branch`") {
			t.Errorf("expected branch info, got: %s", createdBody)
		}
		if !strings.Contains(createdBody, "**Original Issue:** #123") {
			t.Errorf("expected original issue, got: %s", createdBody)
		}
		if len(createdLabels) != 1 || createdLabels[0] != "seraphine-bug" {
			t.Errorf("expected label seraphine-bug, got %v", createdLabels)
		}
	})

	t.Run("NormalRepo_Duplicate", func(t *testing.T) {
		client := github.NewClient(nil)

		// Mock listOpenIssuesProvider to return a duplicate issue
		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			title := "Issue Container Startup Failed"
			num := 99
			return []*github.Issue{
				{
					Number: &num,
					Title:  &title,
				},
			}, nil
		}

		err := createIssueWithDeduplication(context.Background(), client, "dest-owner", "dest-repo", "target-owner", "target-repo", "my-branch", 123, fmt.Errorf("some error"), "my log")
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
	})

	t.Run("FallbackRepo_Success", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var createCalled bool
		mux.HandleFunc("/repos/dest-owner/devcontainer-manager/issues", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				createCalled = true
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"number": 102}`)
				return
			}
		})

		// Mock listOpenIssuesProvider to return an issue with title matching but NO target repo reference in body
		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			title := "Issue Container Startup Failed"
			body := "Some other description without the target repo reference"
			num := 99
			return []*github.Issue{
				{
					Number: &num,
					Title:  &title,
					Body:   &body,
				},
			}, nil
		}

		err := createIssueWithDeduplication(context.Background(), client, "dest-owner", "devcontainer-manager", "target-owner", "target-repo", "my-branch", 123, fmt.Errorf("some error"), "my log")
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
		if !createCalled {
			t.Error("expected new issue to be created in devcontainer-manager since target repo didn't match")
		}
	})

	t.Run("FallbackRepo_Duplicate", func(t *testing.T) {
		client := github.NewClient(nil)

		// Mock listOpenIssuesProvider to return an issue with title matching AND target repo reference in body
		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			title := "Issue Container Startup Failed"
			body := "Stuff...\n**Target Repository:** target-owner/target-repo\nMore stuff..."
			num := 99
			return []*github.Issue{
				{
					Number: &num,
					Title:  &title,
					Body:   &body,
				},
			}, nil
		}

		err := createIssueWithDeduplication(context.Background(), client, "dest-owner", "devcontainer-manager", "target-owner", "target-repo", "my-branch", 123, fmt.Errorf("some error"), "my log")
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}
	})

	t.Run("Truncation", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var createdBody string

		mux.HandleFunc("/repos/dest-owner/dest-repo/issues", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost {
				var req struct {
					Body string `json:"body"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
					createdBody = req.Body
				}
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, `{"number": 103}`)
				return
			}
		})

		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			return []*github.Issue{}, nil
		}

		// Create a log that is 70,000 characters long
		longLog := strings.Repeat("A", 70000)
		err := createIssueWithDeduplication(context.Background(), client, "dest-owner", "dest-repo", "target-owner", "target-repo", "my-branch", 123, fmt.Errorf("some error"), longLog)
		if err != nil {
			t.Errorf("expected no error, got %v", err)
		}

		parts := strings.Split(createdBody, "```\n")
		if len(parts) < 2 {
			t.Fatalf("could not locate code block in created body: %s", createdBody)
		}
		codeBlock := parts[1]
		if !strings.Contains(codeBlock, "[logs truncated due to size limit] ...\n") {
			t.Errorf("expected code block to contain truncation message, got: %s", codeBlock)
		}

		logPart := strings.TrimPrefix(codeBlock, "Error: some error\n")
		logPart = strings.TrimSuffix(logPart, "\n")
		if len(logPart) != 65000 {
			t.Errorf("expected truncated log content to be exactly 65000 characters, got %d", len(logPart))
		}
		expectedPrefix := "[logs truncated due to size limit] ...\n" + strings.Repeat("A", 65000-len("[logs truncated due to size limit] ...\n"))
		if logPart != expectedPrefix {
			t.Errorf("truncated log content does not match expected prefix/format")
		}
	})
}

// TestReportStartupFailure_Fallback verifies that when reportStartupFailure fails to write to the
// target repository (e.g. due to a 403 Forbidden permission error), it correctly falls back
// to writing the startup failure issue to the devcontainer-manager repository.
func TestReportStartupFailure_Fallback(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	var targetListCalled, targetCreateCalled bool
	var fallbackListCalled, fallbackCreateCalled bool

	// Mock target repo issues endpoint
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			targetCreateCalled = true
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message": "Resource not accessible by integration", "documentation_url": "https://docs.github.com"}`)
			return
		}
		targetListCalled = true
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	// Mock fallback repo issues endpoint
	mux.HandleFunc("/repos/brotherlogic/devcontainer-manager/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			fallbackCreateCalled = true
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"number": 287}`)
			return
		}
		fallbackListCalled = true
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	// Mock listOpenIssuesProvider to fall back to the mock client endpoint
	originalListProvider := listOpenIssuesProvider
	defer func() { listOpenIssuesProvider = originalListProvider }()
	listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
		// Mock list behavior by fetching from client Issues service directly to match mock server
		issues, _, err := cl.Issues.ListByRepo(ctx, owner, repo, &github.IssueListByRepoOptions{State: "open"})
		return issues, err
	}

	reportStartupFailure(context.Background(), client, "test-owner", "test-repo", "feature/my-branch_42", 42, fmt.Errorf("some startup error"), "some log output")

	if !targetListCalled {
		t.Error("expected list issues on target repository to be called")
	}
	if !targetCreateCalled {
		t.Error("expected create issue on target repository to be called")
	}
	if !fallbackListCalled {
		t.Error("expected list issues on fallback repository to be called")
	}
	if !fallbackCreateCalled {
		t.Error("expected create issue on fallback repository to be called")
	}
}

func TestProcessManualUpRequest_FailureTriggersReportStartupFailure(t *testing.T) {
	// Create mock GitHub server
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	// Inject gitHubClientProvider mock
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Mock listOpenIssuesProvider to fall back to the mock client endpoint
	originalListProvider := listOpenIssuesProvider
	defer func() { listOpenIssuesProvider = originalListProvider }()
	listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
		issues, _, err := cl.Issues.ListByRepo(ctx, owner, repo, &github.IssueListByRepoOptions{State: "open"})
		return issues, err
	}

	// Mock commandRunner
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			return []byte("failed to start container: port conflict"), fmt.Errorf("exit status 1")
		}
		if name == "docker" && len(args) > 0 && args[0] == "rm" {
			return []byte("removed"), nil
		}
		return []byte(""), nil
	}

	// Capture GitHub API requests
	var mu sync.Mutex
	var createCalled bool
	var capturedBody string
	postDone := make(chan struct{})
	var closeOnce sync.Once
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var reqBody struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			json.NewDecoder(r.Body).Decode(&reqBody)
			mu.Lock()
			createCalled = true
			capturedBody = reqBody.Body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"number": 100}`)
			closeOnce.Do(func() { close(postDone) })
			return
		}
		// List issues
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	// Setup DevcontainerConfig manual request
	manualConfigID := "test-repo-manual-failure"
	manualConfig := &proto.DevcontainerConfig{
		Id: manualConfigID,
		Request: &proto.UpRequest{
			Repo:   "https://github.com/test-owner/test-repo/issues/123",
			Branch: "my-manual-branch",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 123},
			},
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(manualConfigID, manualConfig)
	defer globalCache.Delete(manualConfigID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	processManualUpRequest(context.Background(), manualConfig, &wg, &config{}, sem)
	wg.Wait()

	select {
	case <-postDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reportStartupFailure to POST issue")
	}

	mu.Lock()
	gotCreateCalled := createCalled
	gotBody := capturedBody
	mu.Unlock()

	// Verify GitHub issue creation was triggered with correct content
	if !gotCreateCalled {
		t.Error("expected reportStartupFailure to be triggered and create a GitHub issue, but it was not")
	}
	if !strings.Contains(gotBody, "failed to start container: port conflict") {
		t.Errorf("expected issue body to contain startup log/error, got %q", gotBody)
	}
	if !strings.Contains(gotBody, "* **Branch:** `my-manual-branch`") {
		t.Errorf("expected issue body to contain branch, got %q", gotBody)
	}
	if !strings.Contains(gotBody, "* **Original Issue:** #123") {
		t.Errorf("expected issue body to contain original issue number, got %q", gotBody)
	}
}

func TestProcessManualUpRequest_AdjustsIssueLabels(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()
	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("success"), nil
	}

	var addedLabels []string
	var removedLabels []string
	var mu sync.Mutex

	mux.HandleFunc("/repos/test-owner/test-repo/issues/123", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"number": 123, "labels": [{"name": "seraphine-bug"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/123/labels", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var labels []string
			json.NewDecoder(r.Body).Decode(&labels)
			mu.Lock()
			addedLabels = append(addedLabels, labels...)
			mu.Unlock()
			fmt.Fprint(w, `[]`)
			return
		}
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/123/labels/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			parts := strings.Split(r.URL.Path, "/")
			label := parts[len(parts)-1]
			mu.Lock()
			removedLabels = append(removedLabels, label)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
	})

	manualConfigID := "test-repo-manual-success"
	manualConfig := &proto.DevcontainerConfig{
		Id: manualConfigID,
		Request: &proto.UpRequest{
			Repo:   "https://github.com/test-owner/test-repo/issues/123",
			Branch: "my-manual-branch",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 123},
			},
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(manualConfigID, manualConfig)
	defer globalCache.Delete(manualConfigID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	processManualUpRequest(context.Background(), manualConfig, &wg, &config{}, sem)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	hasCreating := false
	hasReady := false
	for _, l := range addedLabels {
		if l == "container-creating" {
			hasCreating = true
		}
		if l == "container-ready" {
			hasReady = true
		}
	}
	if !hasCreating {
		t.Errorf("expected container-creating label to be added, got addedLabels: %v", addedLabels)
	}
	if !hasReady {
		t.Errorf("expected container-ready label to be added, got addedLabels: %v", addedLabels)
	}
}

func TestProcessManualUpRequest_InjectsPrompt(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var executedCommands []string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		cmdStr := name + " " + strings.Join(args, " ")
		executedCommands = append(executedCommands, cmdStr)
		mu.Unlock()
		return []byte("success"), nil
	}

	manualConfigID := "test-repo-manual-prompt"
	manualConfig := &proto.DevcontainerConfig{
		Id: manualConfigID,
		Request: &proto.UpRequest{
			Repo:   "https://github.com/test-owner/test-repo",
			Prompt: "Custom test prompt",
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(manualConfigID, manualConfig)
	defer globalCache.Delete(manualConfigID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	processManualUpRequest(context.Background(), manualConfig, &wg, &config{}, sem)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()

	foundPrompt := false
	for _, cmd := range executedCommands {
		if strings.Contains(cmd, "Custom test prompt") {
			foundPrompt = true
			break
		}
	}
	if !foundPrompt {
		t.Errorf("expected commandRunner to execute command containing prompt 'Custom test prompt', got: %v", executedCommands)
	}
}

func TestParseOwnerRepo(t *testing.T) {
	tests := []struct {
		input         string
		expectedOwner string
		expectedRepo  string
		expectErr     bool
	}{
		{"git@github.com:brotherlogic/devcontainer-manager.git", "brotherlogic", "devcontainer-manager", false},
		{"https://github.com/brotherlogic/devcontainer-manager", "brotherlogic", "devcontainer-manager", false},
		{"https://github.com/brotherlogic/devcontainer-manager/issues/318", "brotherlogic", "devcontainer-manager", false},
		{"brotherlogic/devcontainer-manager", "brotherlogic", "devcontainer-manager", false},
		{"git@github.com:brotherlogic/devcontainer-manager@feature/mybranch", "brotherlogic", "devcontainer-manager", false},
		{"invalidrepo", "", "", true},
	}

	for _, tc := range tests {
		owner, repo, err := parseOwnerRepo(tc.input)
		if tc.expectErr {
			if err == nil {
				t.Errorf("expected error for input %q, got nil", tc.input)
			}
		} else {
			if err != nil {
				t.Errorf("unexpected error for input %q: %v", tc.input, err)
			}
			if owner != tc.expectedOwner || repo != tc.expectedRepo {
				t.Errorf("parseOwnerRepo(%q) = (%q, %q), expected (%q, %q)", tc.input, owner, repo, tc.expectedOwner, tc.expectedRepo)
			}
		}
	}
}

func TestGHGitClient(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	// Mock branch endpoint
	mux.HandleFunc("/repos/test-owner/test-repo/branches/existing-branch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"name": "existing-branch"}`)
	})

	// Mock get repo endpoint
	mux.HandleFunc("/repos/test-owner/test-repo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"default_branch": "main"}`)
	})

	// Mock git ref endpoint for main branch
	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/main", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref": "refs/heads/main", "object": {"sha": "sha123"}}`)
	})

	// Mock git ref endpoint for new branch check
	mux.HandleFunc("/repos/test-owner/test-repo/git/ref/heads/new-branch", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
	})

	// Mock git refs POST for branch creation
	mux.HandleFunc("/repos/test-owner/test-repo/git/refs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"ref": "refs/heads/new-branch", "object": {"sha": "sha123"}}`)
	})

	ghClient := &ghGitClient{}

	// Test BranchExists
	exists, err := ghClient.BranchExists(context.Background(), "test-owner/test-repo", "existing-branch")
	if err != nil || !exists {
		t.Errorf("expected branch to exist, got exists=%v, err=%v", exists, err)
	}

	nonExists, err := ghClient.BranchExists(context.Background(), "test-owner/test-repo", "non-existing-branch")
	if err != nil || nonExists {
		t.Errorf("expected branch to not exist, got exists=%v, err=%v", nonExists, err)
	}

	// Test GetDefaultBranch
	defaultBranch, err := ghClient.GetDefaultBranch(context.Background(), "test-owner/test-repo")
	if err != nil || defaultBranch != "main" {
		t.Errorf("expected default branch 'main', got %q, err=%v", defaultBranch, err)
	}

	// Test CreateBranch
	err = ghClient.CreateBranch(context.Background(), "test-owner/test-repo", "new-branch", "main")
	if err != nil {
		t.Errorf("unexpected error creating branch: %v", err)
	}
}

func TestTriggerRunLoop(t *testing.T) {
	// Clear channel
	select {
	case <-triggerRunChan:
	default:
	}

	triggerRunLoop()

	select {
	case <-triggerRunChan:
		// Success
	default:
		t.Error("expected triggerRunChan to receive a signal")
	}
}

func TestProcessManualUpRequest_SSHURLConversion(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		return []byte("success"), nil
	}

	manualConfigID := "test-repo-manual-http-url"
	manualConfig := &proto.DevcontainerConfig{
		Id: manualConfigID,
		Request: &proto.UpRequest{
			Repo:   "https://github.com/brotherlogic/devcontainer-manager/issues/308",
			Branch: "feature/test-branch",
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(manualConfigID, manualConfig)
	defer globalCache.Delete(manualConfigID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	processManualUpRequest(context.Background(), manualConfig, &wg, &config{}, sem)
	wg.Wait()

	expectedURL := "git@github.com:brotherlogic/devcontainer-manager@feature/test-branch"
	var found bool
	for _, cmd := range capturedCommands {
		if len(cmd) > 3 && cmd[0] == devpodExe && cmd[1] == "up" {
			if cmd[2] == expectedURL {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("expected devpod up command to be called with repo URL %q, captured commands: %v", expectedURL, capturedCommands)
	}
}

func TestManualIssueContainerNotCleanedUpWhenOpen(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	origClientProvider := gitHubClientProvider
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}
	defer func() { gitHubClientProvider = origClientProvider }()

	tmpFile, err := os.CreateTemp("", "container.list.*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	content := "test-owner/test-repo\n"
	if _, err := tmpFile.WriteString(content); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// devpod list returns test-repo-311 (an open manual issue container without seraphine label)
			return []byte(`[{"id":"test-repo-311","source":{"gitRepository":"git@github.com:test-owner/test-repo@main"}}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo-311|sh.loft.devpod.workspace.id=test-repo-311\n"), nil
		}
		return []byte("success"), nil
	}

	// Mock GitHub API: Issue 311 is open with label container-ready (no seraphine prefix)
	mux.HandleFunc("/repos/test-owner/test-repo/issues/311", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 311, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "container-ready"}]}`)
	})

	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	manualConfigID := "test-repo-311"
	globalCache.SetManual(manualConfigID, true)
	defer globalCache.Delete(manualConfigID)

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify that devpod stop and devpod delete were NOT called for manual container test-repo-311
	for _, cmd := range capturedCommands {
		if len(cmd) >= 3 && cmd[0] == devpodExe && (cmd[1] == "stop" || cmd[1] == "delete") && cmd[2] == manualConfigID {
			t.Errorf("expected devpod %s NOT to be called for open manual issue container %s, but it was called", cmd[1], manualConfigID)
		}
	}
}

func TestProcessManualUpRequest_HarnessPi_Success(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			cmdStr := args[3]
			if strings.Contains(cmdStr, "command -v pi") {
				// Simulate pi missing initially
				return []byte(""), fmt.Errorf("pi not found")
			}
			if strings.Contains(cmdStr, "pi.dev") {
				// Simulate installation success
				return []byte("installed pi"), nil
			}
			if strings.Contains(cmdStr, "has-session") {
				return []byte("session exists"), nil
			}
		}
		return []byte("success"), nil
	}

	configID := "test-repo-pi-1"
	devConfig := &proto.DevcontainerConfig{
		Id: configID,
		Request: &proto.UpRequest{
			Repo:    "brotherlogic/test-repo",
			Branch:  "main",
			Prompt:  "Run pi task",
			Harness: proto.Harness_HARNESS_PI,
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 349},
			},
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(configID, devConfig)
	defer globalCache.Delete(configID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	cfg := &config{
		startupCommand: "",
	}

	processManualUpRequest(context.Background(), devConfig, &wg, cfg, sem)
	wg.Wait()

	// Verify command -v pi check was called
	var foundPiCheck, foundPiInstall, foundPiSendKeys bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "ssh" && cmd[2] == configID && cmd[3] == "--command" {
			c := cmd[4]
			if strings.Contains(c, "command -v pi") {
				foundPiCheck = true
			}
			if strings.Contains(c, "pi.dev") {
				foundPiInstall = true
			}
			if strings.Contains(c, "send-keys") && strings.Contains(c, "pi --prompt") && strings.Contains(c, "Run pi task") {
				foundPiSendKeys = true
			}
		}
	}

	if !foundPiCheck {
		t.Errorf("expected command -v pi check to be run via devpod ssh, captured: %v", capturedCommands)
	}
	if !foundPiInstall {
		t.Errorf("expected pi.dev installation script to be run when pi was missing, captured: %v", capturedCommands)
	}
	if !foundPiSendKeys {
		t.Errorf("expected tmux send-keys with pi --prompt 'Run pi task' to be injected, captured: %v", capturedCommands)
	}

	cached, ok := globalCache.Get(configID)
	if !ok || cached.State != proto.State_DCM_READY {
		t.Errorf("expected container state DCM_READY, got: %v (exists: %v)", cached, ok)
	}
}

func TestProcessManualUpRequest_HarnessPi_InstallationFailure(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			cmdStr := args[3]
			if strings.Contains(cmdStr, "command -v pi") {
				return []byte(""), fmt.Errorf("pi not found")
			}
			if strings.Contains(cmdStr, "pi.dev") {
				return []byte("failed install"), fmt.Errorf("pi installation failed")
			}
			if strings.Contains(cmdStr, "has-session") {
				return []byte("session exists"), nil
			}
		}
		return []byte("success"), nil
	}

	configID := "test-repo-pi-fail"
	devConfig := &proto.DevcontainerConfig{
		Id: configID,
		Request: &proto.UpRequest{
			Repo:    "brotherlogic/test-repo",
			Branch:  "main",
			Prompt:  "Run pi task",
			Harness: proto.Harness_HARNESS_PI,
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 349},
			},
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(configID, devConfig)
	defer globalCache.Delete(configID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	cfg := &config{
		startupCommand: "",
	}

	processManualUpRequest(context.Background(), devConfig, &wg, cfg, sem)
	wg.Wait()

	cached, ok := globalCache.Get(configID)
	if !ok {
		t.Fatalf("expected container in cache")
	}
	if cached.State != proto.State_DCM_FAILED {
		t.Errorf("expected state DCM_FAILED upon installation failure, got %v", cached.State)
	}

	var foundDelete bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "delete" && cmd[2] == configID {
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Errorf("expected devpod delete to be called for failed container, captured: %v", capturedCommands)
	}
}

// TestProcessManualUpRequest_HarnessPi_InjectionFailure verifies that when HARNESS_PI command injection fails via tmux send-keys,
// the devcontainer state is transitioned to DCM_FAILED and the container cleanup is triggered.
func TestProcessManualUpRequest_HarnessPi_InjectionFailure(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			cmdStr := args[3]
			if strings.Contains(cmdStr, "command -v pi") {
				return []byte("pi"), nil
			}
			if strings.Contains(cmdStr, "has-session") {
				return []byte("session exists"), nil
			}
			if strings.Contains(cmdStr, "send-keys") {
				return []byte("injection failed"), fmt.Errorf("tmux send-keys failed")
			}
		}
		return []byte("success"), nil
	}

	configID := "test-repo-pi-inject-fail"
	devConfig := &proto.DevcontainerConfig{
		Id: configID,
		Request: &proto.UpRequest{
			Repo:    "brotherlogic/test-repo",
			Branch:  "main",
			Prompt:  "Run pi task",
			Harness: proto.Harness_HARNESS_PI,
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 349},
			},
		},
		State: proto.State_DCM_RECEIVED,
	}
	globalCache.Update(configID, devConfig)
	defer globalCache.Delete(configID)

	var wg sync.WaitGroup
	sem := make(chan struct{}, 1)
	sem <- struct{}{}
	wg.Add(1)

	cfg := &config{
		startupCommand: "",
	}

	processManualUpRequest(context.Background(), devConfig, &wg, cfg, sem)
	wg.Wait()

	cached, ok := globalCache.Get(configID)
	if !ok {
		t.Fatalf("expected container in cache")
	}
	if cached.State != proto.State_DCM_FAILED {
		t.Errorf("expected state DCM_FAILED upon injection failure, got %v", cached.State)
	}

	var foundDelete bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && cmd[1] == "delete" && cmd[2] == configID {
			foundDelete = true
		}
	}
	if !foundDelete {
		t.Errorf("expected devpod delete to be called for failed container, captured: %v", capturedCommands)
	}
}

// TestProcessManualUpRequest_HarnessUnspecified_ReturnsError verifies that an Up RPC request with HARNESS_UNSPECIFIED returns an InvalidArgument status error.
func TestProcessManualUpRequest_HarnessUnspecified_ReturnsError(t *testing.T) {
	mgrServer := srvPkg.NewServer(globalCache, nil)
	req := &proto.UpRequest{
		Repo:    "brotherlogic/test-repo",
		Branch:  "main",
		Harness: proto.Harness_HARNESS_UNSPECIFIED,
	}
	_, err := mgrServer.Up(context.Background(), req)
	if err == nil {
		t.Fatalf("expected error for HARNESS_UNSPECIFIED, got nil")
	}
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.InvalidArgument {
		t.Errorf("expected InvalidArgument status error, got status: %v (err: %v)", st.Code(), err)
	}
	expectedMsg := "harness must be explicitly specified"
	if !strings.Contains(st.Message(), expectedMsg) {
		t.Errorf("expected error message to contain %q, got %q", expectedMsg, st.Message())
	}
}

func TestDevpodCLISerialization(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var activeInvocations int32
	var maxActiveInvocations int32

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if isDevpodCommand(name) {
			current := atomic.AddInt32(&activeInvocations, 1)
			defer atomic.AddInt32(&activeInvocations, -1)

			for {
				max := atomic.LoadInt32(&maxActiveInvocations)
				if current <= max {
					break
				}
				if atomic.CompareAndSwapInt32(&maxActiveInvocations, max, current) {
					break
				}
			}

			time.Sleep(10 * time.Millisecond)
		}
		return []byte("ok"), nil
	}

	var wg sync.WaitGroup
	goroutines := 10
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_, _ = runCommandWithLog("test-repo", devpodExe, "up", fmt.Sprintf("id-%d", id))
		}(i)
	}
	wg.Wait()

	if maxActiveInvocations != 1 {
		t.Errorf("expected max active devpod CLI invocations to be 1 (serialized), got %d", maxActiveInvocations)
	}
}

func TestAdjustIssueLabels_ReasonLogging(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	var addedLabels []string
	var removedLabels []string
	var mu sync.Mutex

	mux.HandleFunc("/repos/test-owner/test-repo/issues/373", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"number": 373, "labels": [{"name": "container-creating"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/373/labels", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var labels []string
			json.NewDecoder(r.Body).Decode(&labels)
			mu.Lock()
			addedLabels = append(addedLabels, labels...)
			mu.Unlock()
			fmt.Fprint(w, `[]`)
			return
		}
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/373/labels/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			parts := strings.Split(r.URL.Path, "/")
			label := parts[len(parts)-1]
			mu.Lock()
			removedLabels = append(removedLabels, label)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
	})

	adjustIssueLabels(context.Background(), client, "test-owner", "test-repo", 373, "container-failed", []string{"container-creating", "container-ready"}, "startup command injection failed: pi installation error")

	mu.Lock()
	defer mu.Unlock()
	if len(addedLabels) != 1 || addedLabels[0] != "container-failed" {
		t.Errorf("expected added label 'container-failed', got: %v", addedLabels)
	}
	if len(removedLabels) != 1 || removedLabels[0] != "container-creating" {
		t.Errorf("expected removed label 'container-creating', got: %v", removedLabels)
	}
}

func TestTokenExtractionAndComment_Success(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	origClientProvider := gitHubClientProvider
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}
	defer func() { gitHubClientProvider = origClientProvider }()

	var commentPosted bool
	var commentBody string
	var mu sync.Mutex

	mux.HandleFunc("/repos/test-owner/test-repo/issues/385/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var comment struct {
				Body string `json:"body"`
			}
			json.NewDecoder(r.Body).Decode(&comment)
			mu.Lock()
			commentPosted = true
			commentBody = comment.Body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 12345}`)
			return
		}
	})

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" {
			return []byte(`{"total_tokens": 15420}`), nil
		}
		return []byte("success"), nil
	}

	containerID := "test-owner-test-repo-385"
	devConfig := &proto.DevcontainerConfig{
		Id: containerID,
		Request: &proto.UpRequest{
			Repo: "test-owner/test-repo",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 385},
			},
		},
	}
	globalCache.Update(containerID, devConfig)
	defer globalCache.Delete(containerID)

	err := deleteContainer("test-owner/test-repo", containerID)
	if err != nil {
		t.Fatalf("expected deleteContainer to succeed, got: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !commentPosted {
		t.Errorf("expected GitHub comment to be posted upon deletion, but it was not")
	}
	if !strings.Contains(commentBody, "15420") || !strings.Contains(commentBody, "EXTRACTION_SUCCESS") {
		t.Errorf("expected comment body to contain total tokens 15420 and EXTRACTION_SUCCESS, got: %q", commentBody)
	}
}

func TestTokenExtractionAndComment_ExtractionFailure(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	origClientProvider := gitHubClientProvider
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}
	defer func() { gitHubClientProvider = origClientProvider }()

	var commentPosted bool
	var commentBody string
	var mu sync.Mutex

	mux.HandleFunc("/repos/test-owner/test-repo/issues/385/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var comment struct {
				Body string `json:"body"`
			}
			json.NewDecoder(r.Body).Decode(&comment)
			mu.Lock()
			commentPosted = true
			commentBody = comment.Body
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 12346}`)
			return
		}
	})

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" {
			return nil, fmt.Errorf("ssh connection refused")
		}
		return []byte("success"), nil
	}

	containerID := "test-owner-test-repo-385"
	devConfig := &proto.DevcontainerConfig{
		Id: containerID,
		Request: &proto.UpRequest{
			Repo: "test-owner/test-repo",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 385},
			},
		},
	}
	globalCache.Update(containerID, devConfig)
	defer globalCache.Delete(containerID)

	err := deleteContainer("test-owner/test-repo", containerID)
	if err != nil {
		t.Fatalf("expected deleteContainer to succeed despite extraction failure, got: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !commentPosted {
		t.Errorf("expected GitHub comment to be posted with EXTRACTION_FAILED status")
	}
	if !strings.Contains(commentBody, "EXTRACTION_FAILED") {
		t.Errorf("expected comment body to contain EXTRACTION_FAILED, got: %q", commentBody)
	}
}

func TestTokenExtractionAndComment_GitHubAPIFailure(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	origClientProvider := gitHubClientProvider
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}
	defer func() { gitHubClientProvider = origClientProvider }()

	mux.HandleFunc("/repos/test-owner/test-repo/issues/385/comments", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message": "Internal Server Error"}`)
	})

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var deleted bool
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" {
			return []byte(`{"total_tokens": 1000}`), nil
		}
		if name == devpodExe && len(args) >= 2 && args[0] == "delete" {
			deleted = true
		}
		return []byte("success"), nil
	}

	containerID := "test-owner-test-repo-385"
	devConfig := &proto.DevcontainerConfig{
		Id: containerID,
		Request: &proto.UpRequest{
			Repo: "test-owner/test-repo",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 385},
			},
		},
	}
	globalCache.Update(containerID, devConfig)
	defer globalCache.Delete(containerID)

	err := deleteContainer("test-owner/test-repo", containerID)
	if err != nil {
		t.Fatalf("expected deleteContainer to complete cleanly despite GitHub API failure, got: %v", err)
	}

	if !deleted {
		t.Errorf("expected devpod delete to be called despite GitHub API failure")
	}
}

func TestRunDockerPrune_Success(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var captured [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		captured = append(captured, append([]string{name}, args...))
		return []byte("deleted"), nil
	}

	runDockerPrune()

	expectedCmds := [][]string{
		{"docker", "container", "prune", "-f"},
		{"docker", "image", "prune", "-af"},
		{"docker", "builder", "prune", "-f"},
	}

	if len(captured) != len(expectedCmds) {
		t.Fatalf("expected %d commands, got %d", len(expectedCmds), len(captured))
	}

	for i, expected := range expectedCmds {
		if len(captured[i]) != len(expected) {
			t.Errorf("command %d length mismatch: expected %v, got %v", i, expected, captured[i])
			continue
		}
		for j := range expected {
			if captured[i][j] != expected[j] {
				t.Errorf("command %d arg %d mismatch: expected %q, got %q", i, j, expected[j], captured[i][j])
			}
		}
	}
}

func TestParseDiskUsage(t *testing.T) {
	tests := []struct {
		name        string
		output      string
		expected    int
		expectError bool
	}{
		{
			name: "Standard df output Linux",
			output: `Filesystem      Size  Used Avail Use% Mounted on
/dev/root        98G   45G   53G  46% /`,
			expected:    46,
			expectError: false,
		},
		{
			name: "High usage output",
			output: `Filesystem     1K-blocks      Used Available Use% Mounted on
overlay        209600768 188640691  20960077  90% /`,
			expected:    90,
			expectError: false,
		},
		{
			name: "Zero percent usage",
			output: `Filesystem     1K-blocks  Used Available Use% Mounted on
/dev/sda1      1000000       0   1000000   0% /`,
			expected:    0,
			expectError: false,
		},
		{
			name: "100 percent usage",
			output: `Filesystem     1K-blocks     Used Available Use% Mounted on
/dev/sda1      1000000    1000000         0 100% /`,
			expected:    100,
			expectError: false,
		},
		{
			name:        "Invalid output",
			output:      "invalid df output with no percentage",
			expected:    0,
			expectError: true,
		},
		{
			name:        "Empty output",
			output:      "",
			expected:    0,
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage, err := parseDiskUsage(tt.output)
			if (err != nil) != tt.expectError {
				t.Fatalf("parseDiskUsage() error = %v, expectError %v", err, tt.expectError)
			}
			if usage != tt.expected {
				t.Errorf("parseDiskUsage() = %d, expected %d", usage, tt.expected)
			}
		})
	}
}

func TestIsDiskUsageAboveThreshold(t *testing.T) {
	tests := []struct {
		usage     int
		threshold int
		expected  bool
	}{
		{usage: 84, threshold: 85, expected: false},
		{usage: 85, threshold: 85, expected: false},
		{usage: 86, threshold: 85, expected: true},
		{usage: 90, threshold: 85, expected: true},
	}

	for _, tt := range tests {
		result := isDiskUsageAboveThreshold(tt.usage, tt.threshold)
		if result != tt.expected {
			t.Errorf("isDiskUsageAboveThreshold(%d, %d) = %v, expected %v", tt.usage, tt.threshold, result, tt.expected)
		}
	}
}

func TestRunDockerPrune_ErrorHandling(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var captured [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		captured = append(captured, append([]string{name}, args...))
		return []byte("error output"), fmt.Errorf("prune error")
	}

	// Should execute all prune steps despite errors without panicking
	runDockerPrune()

	if len(captured) != 3 {
		t.Errorf("expected 3 commands to be attempted even with errors, got %d", len(captured))
	}
}

func TestHasOpenHighDiskUsageIssue(t *testing.T) {
	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	t.Run("OpenIssueExists", func(t *testing.T) {
		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == "gh" && len(args) > 1 && args[1] == "list" {
				return []byte(`[{"number":421,"title":"High Disk Usage Alert: 100%"}]`), nil
			}
			return []byte(""), nil
		}

		hasOpen, err := hasOpenHighDiskUsageIssue()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !hasOpen {
			t.Errorf("expected hasOpen to be true, got false")
		}
	})

	t.Run("NoOpenIssues", func(t *testing.T) {
		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == "gh" && len(args) > 1 && args[1] == "list" {
				return []byte(`[]`), nil
			}
			return []byte(""), nil
		}

		hasOpen, err := hasOpenHighDiskUsageIssue()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if hasOpen {
			t.Errorf("expected hasOpen to be false, got true")
		}
	})

	t.Run("OtherIssuesOnly", func(t *testing.T) {
		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == "gh" && len(args) > 1 && args[1] == "list" {
				return []byte(`[{"number":407,"title":"Verify Docker container liveness"}]`), nil
			}
			return []byte(""), nil
		}

		hasOpen, err := hasOpenHighDiskUsageIssue()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if hasOpen {
			t.Errorf("expected hasOpen to be false, got true")
		}
	})

	t.Run("CommandError", func(t *testing.T) {
		commandRunner = func(name string, args ...string) ([]byte, error) {
			return nil, fmt.Errorf("gh cli error")
		}

		_, err := hasOpenHighDiskUsageIssue()
		if err == nil {
			t.Errorf("expected error when gh command fails, got nil")
		}
	})
}

func TestCreateHighDiskUsageIssue(t *testing.T) {
	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	var capturedCommands [][]string
	var mockError error

	commandRunner = func(name string, args ...string) ([]byte, error) {
		cmd := append([]string{name}, args...)
		capturedCommands = append(capturedCommands, cmd)
		if name == "gh" && len(args) > 1 && args[1] == "list" {
			return []byte("[]"), mockError
		}
		if name == "gh" && len(args) > 1 && args[1] == "create" {
			return []byte("https://github.com/brotherlogic/devcontainer-manager/issues/999"), mockError
		}
		return []byte(""), mockError
	}

	diskDetails := "Filesystem 98G 90G 8G 90% /"

	// Case 1: Below or at threshold (85%), gh commands should NOT be called
	capturedCommands = nil
	err := createHighDiskUsageIssue(85, diskDetails)
	if err != nil {
		t.Fatalf("unexpected error for 85%% disk usage: %v", err)
	}
	if len(capturedCommands) > 0 {
		t.Errorf("expected commandRunner not to be invoked for 85%% usage, but got %v", capturedCommands)
	}

	// Case 2: Above threshold (90%), no existing issue -> gh issue list then gh issue create MUST be called
	capturedCommands = nil
	err = createHighDiskUsageIssue(90, diskDetails)
	if err != nil {
		t.Fatalf("unexpected error for 90%% disk usage: %v", err)
	}
	var createdCmd []string
	for _, cmd := range capturedCommands {
		if len(cmd) > 2 && cmd[0] == "gh" && cmd[2] == "create" {
			createdCmd = cmd
			break
		}
	}
	if createdCmd == nil {
		t.Fatalf("expected gh issue create command, captured: %v", capturedCommands)
	}
	expectedSubArgs := []string{"gh", "issue", "create", "-R", "brotherlogic/devcontainer-manager"}
	for i, sub := range expectedSubArgs {
		if createdCmd[i] != sub {
			t.Errorf("expected arg[%d] to be %s, got %s", i, sub, createdCmd[i])
		}
	}
	// Check title and body in args
	var foundTitle, foundBody bool
	for i, arg := range createdCmd {
		if arg == "--title" && i+1 < len(createdCmd) {
			if strings.Contains(createdCmd[i+1], "90%") {
				foundTitle = true
			}
		}
		if arg == "--body" && i+1 < len(createdCmd) {
			if strings.Contains(createdCmd[i+1], diskDetails) {
				foundBody = true
			}
		}
	}
	if !foundTitle {
		t.Errorf("expected title to contain '90%%', args: %v", createdCmd)
	}
	if !foundBody {
		t.Errorf("expected body to contain disk details %q, args: %v", diskDetails, createdCmd)
	}

	// Case 3: Duplicate prevention - existing open issue prevents create
	capturedCommands = nil
	commandRunner = func(name string, args ...string) ([]byte, error) {
		cmd := append([]string{name}, args...)
		capturedCommands = append(capturedCommands, cmd)
		if name == "gh" && len(args) > 1 && args[1] == "list" {
			return []byte(`[{"number":421,"title":"High Disk Usage Alert: 100%"}]`), nil
		}
		if name == "gh" && len(args) > 1 && args[1] == "create" {
			return []byte("https://github.com/brotherlogic/devcontainer-manager/issues/999"), nil
		}
		return []byte(""), nil
	}
	err = createHighDiskUsageIssue(90, diskDetails)
	if err != nil {
		t.Fatalf("unexpected error when duplicate issue exists: %v", err)
	}
	for _, cmd := range capturedCommands {
		if len(cmd) > 2 && cmd[0] == "gh" && cmd[2] == "create" {
			t.Errorf("expected gh issue create NOT to be invoked when duplicate exists, but got: %v", cmd)
		}
	}

	// Case 4: gh issue create returns error
	capturedCommands = nil
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == "gh" && len(args) > 1 && args[1] == "list" {
			return []byte("[]"), nil
		}
		return nil, fmt.Errorf("gh command failed")
	}
	err = createHighDiskUsageIssue(90, diskDetails)
	if err == nil {
		t.Errorf("expected error when gh create command fails, got nil")
	}

	// Case 5: gh issue list returns error - fails safely and does not create issue
	capturedCommands = nil
	commandRunner = func(name string, args ...string) ([]byte, error) {
		cmd := append([]string{name}, args...)
		capturedCommands = append(capturedCommands, cmd)
		if name == "gh" && len(args) > 1 && args[1] == "list" {
			return nil, fmt.Errorf("gh list failed")
		}
		return []byte("https://github.com/brotherlogic/devcontainer-manager/issues/999"), nil
	}
	err = createHighDiskUsageIssue(90, diskDetails)
	if err == nil {
		t.Errorf("expected error when gh list command fails, got nil")
	}
	for _, cmd := range capturedCommands {
		if len(cmd) > 2 && cmd[0] == "gh" && cmd[2] == "create" {
			t.Errorf("expected gh issue create NOT to be invoked when gh list fails, but got: %v", cmd)
		}
	}
}

func TestRunPeriodicDiskCleanup(t *testing.T) {
	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	var executedCmds [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		full := append([]string{name}, args...)
		executedCmds = append(executedCmds, full)
		if name == "df" {
			return []byte("Filesystem 100G 90G 10G 90% /\n"), nil
		}
		if name == "gh" && len(args) > 1 && args[1] == "list" {
			return []byte("[]"), nil
		}
		if name == "gh" && len(args) > 1 && args[1] == "create" {
			return []byte("https://github.com/brotherlogic/devcontainer-manager/issues/1001"), nil
		}
		return []byte("success"), nil
	}

	runPeriodicDiskCleanup()

	var foundDockerPrune, foundDF, foundGHIssue bool
	for _, cmd := range executedCmds {
		if len(cmd) > 0 && cmd[0] == "docker" {
			foundDockerPrune = true
		}
		if len(cmd) > 0 && cmd[0] == "df" {
			foundDF = true
		}
		if len(cmd) > 2 && cmd[0] == "gh" && cmd[2] == "create" {
			foundGHIssue = true
		}
	}

	if !foundDockerPrune {
		t.Errorf("expected docker prune commands to be executed")
	}
	if !foundDF {
		t.Errorf("expected df command to be executed")
	}
	if !foundGHIssue {
		t.Errorf("expected gh issue create command to be executed for 90%% disk usage")
	}
}

func TestStartPeriodicDiskCleanup_Lifecycle(t *testing.T) {
	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	var runCount int
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		runCount++
		mu.Unlock()
		if name == "df" {
			return []byte("Filesystem 100G 40G 60G 40% /\n"), nil
		}
		return []byte("ok"), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	startPeriodicDiskCleanup(ctx, 10*time.Millisecond)

	mu.Lock()
	count := runCount
	mu.Unlock()

	if count < 1 {
		t.Errorf("expected startPeriodicDiskCleanup to run at least once, got %d", count)
	}
}

func TestListRunningDockerContainers_Success(t *testing.T) {
	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	dockerOutput := "container1|sh.loft.devpod.workspace.id=ws-1,dev.containers.id=uid-1\n" +
		"/container2|devpod.workspace.id=ws-2\n" +
		"container3|\n"

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte(dockerOutput), nil
		}
		return []byte(""), nil
	}

	containers, err := listRunningDockerContainers()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(containers) != 3 {
		t.Fatalf("expected 3 containers, got %d", len(containers))
	}
	if containers[0].Names != "container1" || !strings.Contains(containers[0].Labels, "ws-1") {
		t.Errorf("unexpected container[0]: %+v", containers[0])
	}
	if containers[1].Names != "/container2" || !strings.Contains(containers[1].Labels, "ws-2") {
		t.Errorf("unexpected container[1]: %+v", containers[1])
	}
	if containers[2].Names != "container3" || containers[2].Labels != "" {
		t.Errorf("unexpected container[2]: %+v", containers[2])
	}
}

func TestListRunningDockerContainers_Error(t *testing.T) {
	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return nil, fmt.Errorf("docker daemon down")
		}
		return []byte(""), nil
	}

	_, err := listRunningDockerContainers()
	if err == nil {
		t.Fatalf("expected error from listRunningDockerContainers, got nil")
	}
}

func TestIsWorkspaceRunningInDocker(t *testing.T) {
	containers := []DockerContainer{
		{Names: "my-repo", Labels: "foo=bar"},
		{Names: "/another-container", Labels: "sh.loft.devpod.workspace.id=ws-id-1,dev.containers.id=ws-uid-1"},
		{Names: "vsc-container", Labels: "devpod.workspace.id=ws-id-2"},
		{Names: "uid-only-container", Labels: "dev.containers.id=ws-uid-3"},
	}

	tests := []struct {
		name      string
		workspace DevpodWorkspace
		expected  bool
	}{
		{
			name:      "MatchByName",
			workspace: DevpodWorkspace{ID: "my-repo"},
			expected:  true,
		},
		{
			name:      "MatchByDevpodLabelID",
			workspace: DevpodWorkspace{ID: "ws-id-1", UID: "ws-uid-1"},
			expected:  true,
		},
		{
			name:      "MatchByDevpodWorkspaceIDLabel",
			workspace: DevpodWorkspace{ID: "ws-id-2"},
			expected:  true,
		},
		{
			name:      "MatchByDevContainersUIDLabel",
			workspace: DevpodWorkspace{ID: "ws-id-3", UID: "ws-uid-3"},
			expected:  true,
		},
		{
			name:      "NotFound",
			workspace: DevpodWorkspace{ID: "non-existent", UID: "non-existent-uid"},
			expected:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isWorkspaceRunningInDocker(tc.workspace, containers)
			if got != tc.expected {
				t.Errorf("isWorkspaceRunningInDocker(%+v) = %v, expected %v", tc.workspace, got, tc.expected)
			}
		})
	}
}

func TestRun_DevpodWorkspaceMissingFromDocker_Recreated(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// devpod list has test-repo registered on disk
			return []byte(`[{"id": "test-repo"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			// Docker daemon does not have test-repo running (crashed/pruned)
			return []byte("other-container|sh.loft.devpod.workspace.id=other-container\n"), nil
		}
		return []byte("success"), nil
	}

	cfg := &config{
		once:          true,
		containerList: tmpFile.Name(),
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error from run: %v", err)
	}

	var devpodUpCalled bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && len(cmd) > 1 && cmd[1] == "up" {
			for _, arg := range cmd {
				if arg == "test-repo" {
					devpodUpCalled = true
				}
			}
		}
	}

	if !devpodUpCalled {
		t.Errorf("expected devpod up to be called for test-repo when docker container is missing, but it was not called")
	}
}

func TestRun_DockerError_FallsBackToDevpodWorkspaceList(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	origRunner := commandRunner
	defer func() { commandRunner = origRunner }()

	var capturedCommands [][]string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			// Simulate docker daemon error
			return nil, fmt.Errorf("docker daemon connection refused")
		}
		return []byte("success"), nil
	}

	cfg := &config{
		once:          true,
		containerList: tmpFile.Name(),
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error from run: %v", err)
	}

	// Because docker ps errored, it should fall back to devpod workspace list and treat test-repo as running,
	// avoiding mass re-provisioning.
	var devpodUpCalled bool
	for _, cmd := range capturedCommands {
		if cmd[0] == devpodExe && len(cmd) > 1 && cmd[1] == "up" {
			for _, arg := range cmd {
				if arg == "test-repo" {
					devpodUpCalled = true
				}
			}
		}
	}

	if devpodUpCalled {
		t.Errorf("expected devpod up NOT to be called when falling back on docker daemon error, but it was called")
	}
}

func TestExtractTokenUsage_CommandErrorWithStderr(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("cat: /tmp/token_usage.json: No such file or directory\n"), fmt.Errorf("exit status 1")
	}

	usage := extractTokenUsage(context.Background(), "test-repo", "container-123")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected status EXTRACTION_FAILED, got %v", usage.GetStatus())
	}
	expectedReason := fmt.Sprintf("command '%s ssh container-123 --command \"cat /tmp/token_usage.json\"' failed (exit status 1): cat: /tmp/token_usage.json: No such file or directory", devpodExe)
	if usage.GetFailureReason() != expectedReason {
		t.Errorf("expected FailureReason %q, got %q", expectedReason, usage.GetFailureReason())
	}
}

func TestExtractTokenUsage_CommandErrorWithoutStderr(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("   \n"), fmt.Errorf("connection timeout")
	}

	usage := extractTokenUsage(context.Background(), "test-repo", "container-123")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected status EXTRACTION_FAILED, got %v", usage.GetStatus())
	}
	expectedReason := fmt.Sprintf("command '%s ssh container-123 --command \"cat /tmp/token_usage.json\"' failed (connection timeout) with no output", devpodExe)
	if usage.GetFailureReason() != expectedReason {
		t.Errorf("expected FailureReason %q, got %q", expectedReason, usage.GetFailureReason())
	}
}

func TestExtractTokenUsage_ExitStatus1_EmptyOutput_DetailedDiagnostics(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte(""), fmt.Errorf("exit status 1")
	}

	usage := extractTokenUsage(context.Background(), "test-repo", "rose-26")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected status EXTRACTION_FAILED, got %v", usage.GetStatus())
	}
	expectedReason := fmt.Sprintf("command '%s ssh rose-26 --command \"cat /tmp/token_usage.json\"' failed (exit status 1) with no output", devpodExe)
	if usage.GetFailureReason() != expectedReason {
		t.Errorf("expected FailureReason %q, got %q", expectedReason, usage.GetFailureReason())
	}
}

func TestExtractTokenUsage_CommandSucceeded_EmptyOutput(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("   \n"), nil
	}

	usage := extractTokenUsage(context.Background(), "test-repo", "container-123")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected status EXTRACTION_FAILED, got %v", usage.GetStatus())
	}
	expectedReason := fmt.Sprintf("command '%s ssh container-123 --command \"cat /tmp/token_usage.json\"' succeeded but returned empty output", devpodExe)
	if usage.GetFailureReason() != expectedReason {
		t.Errorf("expected FailureReason %q, got %q", expectedReason, usage.GetFailureReason())
	}
}

func TestExtractTokenUsage_MalformedOutput(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte("  invalid token format \n"), nil
	}

	usage := extractTokenUsage(context.Background(), "test-repo", "container-123")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected status EXTRACTION_FAILED, got %v", usage.GetStatus())
	}
	expectedReason := fmt.Sprintf("failed to parse token usage output from command '%s ssh container-123 --command \"cat /tmp/token_usage.json\"': invalid token format", devpodExe)
	if usage.GetFailureReason() != expectedReason {
		t.Errorf("expected FailureReason %q, got %q", expectedReason, usage.GetFailureReason())
	}
}

func TestExtractTokenUsage(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	tests := []struct {
		name          string
		output        string
		cmdErr        error
		wantStatus    proto.ExtractionStatus
		wantTokens    int64
		wantErrReason bool
	}{
		{
			name:       "json zero tokens",
			output:     `{"total_tokens": 0}`,
			wantStatus: proto.ExtractionStatus_EXTRACTION_SUCCESS,
			wantTokens: 0,
		},
		{
			name:       "string zero tokens",
			output:     "0\n",
			wantStatus: proto.ExtractionStatus_EXTRACTION_SUCCESS,
			wantTokens: 0,
		},
		{
			name:       "json positive tokens",
			output:     `{"total_tokens": 1250}`,
			wantStatus: proto.ExtractionStatus_EXTRACTION_SUCCESS,
			wantTokens: 1250,
		},
		{
			name:       "string positive tokens",
			output:     "4242",
			wantStatus: proto.ExtractionStatus_EXTRACTION_SUCCESS,
			wantTokens: 4242,
		},
		{
			name:          "invalid payload",
			output:        "invalid json or number",
			wantStatus:    proto.ExtractionStatus_EXTRACTION_FAILED,
			wantErrReason: true,
		},
		{
			name:          "negative string tokens",
			output:        "-10",
			wantStatus:    proto.ExtractionStatus_EXTRACTION_FAILED,
			wantErrReason: true,
		},
		{
			name:          "negative json tokens",
			output:        `{"total_tokens": -5}`,
			wantStatus:    proto.ExtractionStatus_EXTRACTION_FAILED,
			wantErrReason: true,
		},
		{
			name:          "command failure",
			output:        "",
			cmdErr:        errors.New("exit status 1"),
			wantStatus:    proto.ExtractionStatus_EXTRACTION_FAILED,
			wantErrReason: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			commandRunner = func(name string, args ...string) ([]byte, error) {
				if isDevpodCommand(name) && len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
					return []byte(tc.output), tc.cmdErr
				}
				return nil, errors.New("unexpected command")
			}

			usage := extractTokenUsage(context.Background(), "test-repo", "container-123")
			if usage == nil {
				t.Fatalf("expected non-nil TokenUsage, got nil")
			}
			if usage.GetStatus() != tc.wantStatus {
				t.Errorf("status mismatch: got %v, want %v", usage.GetStatus(), tc.wantStatus)
			}
			if usage.GetTotalTokens() != tc.wantTokens {
				t.Errorf("total_tokens mismatch: got %d, want %d", usage.GetTotalTokens(), tc.wantTokens)
			}
			if tc.wantErrReason && usage.GetFailureReason() == "" {
				t.Errorf("expected non-empty failure reason, got empty")
			}
		})
	}
}

func TestExtractTokenUsage_ContextCancelled(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte(`{"total_tokens": 100}`), nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	usage := extractTokenUsage(ctx, "test-repo", "container-123")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected EXTRACTION_FAILED for cancelled context, got %v", usage.GetStatus())
	}
	if !strings.Contains(usage.GetFailureReason(), "context canceled") {
		t.Errorf("expected failure reason to contain 'context canceled', got %q", usage.GetFailureReason())
	}
}

func TestExtractTokenUsage_ContextTimeout(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	commandRunner = func(name string, args ...string) ([]byte, error) {
		return []byte(`{"total_tokens": 100}`), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer cancel()
	time.Sleep(5 * time.Millisecond)

	usage := extractTokenUsage(ctx, "test-repo", "container-123")
	if usage == nil {
		t.Fatalf("expected non-nil TokenUsage")
	}
	if usage.GetStatus() != proto.ExtractionStatus_EXTRACTION_FAILED {
		t.Errorf("expected EXTRACTION_FAILED for timed out context, got %v", usage.GetStatus())
	}
	if !strings.Contains(usage.GetFailureReason(), "context deadline exceeded") {
		t.Errorf("expected failure reason to contain 'context deadline exceeded', got %q", usage.GetFailureReason())
	}
}

func TestDeleteContainer_ExtractTokenUsageTimeout_ProceedsWithTeardown(t *testing.T) {
	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no github client")
	}

	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	var deleteCalled bool
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "delete" {
			deleteCalled = true
			return []byte("deleted"), nil
		}
		if len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			return nil, context.DeadlineExceeded
		}
		return []byte("ok"), nil
	}

	containerID := "test-container-timeout-teardown"
	globalCache.Update(containerID, &proto.DevcontainerConfig{
		Id:    containerID,
		State: proto.State_DCM_READY,
	})

	err := deleteContainer("brotherlogic/devcontainer-manager", containerID)
	if err != nil {
		t.Fatalf("deleteContainer failed unexpectedly: %v", err)
	}

	if !deleteCalled {
		t.Errorf("expected devpod delete command to be executed despite token extraction timeout")
	}

	if _, ok := globalCache.Get(containerID); ok {
		t.Errorf("expected container %s to be deleted from globalCache", containerID)
	}
}

func TestDeleteContainer_ExtractTokenUsageTimeout_WithIssueReport(t *testing.T) {
	origCommandRunner := commandRunner
	defer func() { commandRunner = origCommandRunner }()

	origGHProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = origGHProvider }()

	var commentCreated bool
	var commentBody string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/issues/431/comments") && r.Method == http.MethodPost {
			commentCreated = true
			var comment struct {
				Body string `json:"body"`
			}
			json.NewDecoder(r.Body).Decode(&comment)
			commentBody = comment.Body
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			w.Write([]byte(`{"id": 12345}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	testClient := github.NewClient(nil)
	baseURL, _ := url.Parse(server.URL + "/")
	testClient.BaseURL = baseURL

	gitHubClientProvider = func() (*github.Client, error) {
		return testClient, nil
	}

	var deleteCalled bool
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "delete" {
			deleteCalled = true
			return []byte("deleted"), nil
		}
		if len(args) >= 4 && args[0] == "ssh" && args[2] == "--command" {
			return nil, context.DeadlineExceeded
		}
		return []byte("ok"), nil
	}

	containerID := "issue-container-timeout"
	globalCache.Update(containerID, &proto.DevcontainerConfig{
		Id:    containerID,
		State: proto.State_DCM_READY,
		Request: &proto.UpRequest{
			Repo: "brotherlogic/devcontainer-manager",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{
					IssueNumber: 431,
				},
			},
		},
	})

	err := deleteContainer("brotherlogic/devcontainer-manager", containerID)
	if err != nil {
		t.Fatalf("deleteContainer failed unexpectedly: %v", err)
	}

	if !deleteCalled {
		t.Errorf("expected devpod delete command to be executed")
	}

	if !commentCreated {
		t.Errorf("expected token usage report comment to be posted")
	}

	if !strings.Contains(commentBody, "EXTRACTION_FAILED") || !strings.Contains(commentBody, "context deadline exceeded") {
		t.Errorf("expected comment body to mention EXTRACTION_FAILED and context deadline exceeded, got: %s", commentBody)
	}

	if _, ok := globalCache.Get(containerID); ok {
		t.Errorf("expected container %s to be deleted from globalCache", containerID)
	}
}

func TestIsNotFoundError(t *testing.T) {
	if isNotFoundError(nil, nil) {
		t.Errorf("expected false for nil error and nil resp")
	}

	resp404 := &github.Response{Response: &http.Response{StatusCode: http.StatusNotFound}}
	if !isNotFoundError(nil, resp404) {
		t.Errorf("expected true for resp with 404 StatusCode")
	}

	resp403 := &github.Response{Response: &http.Response{StatusCode: http.StatusForbidden}}
	if isNotFoundError(nil, resp403) {
		t.Errorf("expected false for resp with 403 StatusCode")
	}

	err404 := &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound}}
	if !isNotFoundError(err404, nil) {
		t.Errorf("expected true for ErrorResponse with 404 StatusCode")
	}

	err403 := &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}}
	if isNotFoundError(err403, nil) {
		t.Errorf("expected false for ErrorResponse with 403 StatusCode")
	}

	genericErr := errors.New("network error")
	if isNotFoundError(genericErr, nil) {
		t.Errorf("expected false for generic network error")
	}
}

func TestGetFileSHA_NotFoundVsError(t *testing.T) {
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	mux.HandleFunc("/repos/owner/repo/contents/existing.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"type":"file","sha":"sha123","name":"existing.sh"}`)
	})

	mux.HandleFunc("/repos/owner/repo/contents/missing.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":"Not Found"}`)
	})

	mux.HandleFunc("/repos/owner/repo/contents/ratelimited.sh", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
	})

	ctx := context.Background()

	// 1. Existing file
	sha, ok, err := getFileSHA(ctx, client, "owner", "repo", "existing.sh", "main")
	if err != nil || !ok || sha != "sha123" {
		t.Fatalf("expected sha123, ok=true, err=nil, got sha=%s, ok=%v, err=%v", sha, ok, err)
	}

	// 2. Missing file (404) -> ok=false, err=nil
	sha, ok, err = getFileSHA(ctx, client, "owner", "repo", "missing.sh", "main")
	if err != nil || ok || sha != "" {
		t.Fatalf("expected empty sha, ok=false, err=nil for 404, got sha=%s, ok=%v, err=%v", sha, ok, err)
	}

	// 3. Rate limited file (403) -> ok=false, err!=nil
	sha, ok, err = getFileSHA(ctx, client, "owner", "repo", "ratelimited.sh", "main")
	if err == nil || ok || sha != "" {
		t.Fatalf("expected error on 403, got sha=%s, ok=%v, err=%v", sha, ok, err)
	}
}

func TestGetRepoCompositeSHA_TransientErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("success with scripts", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		devcontainerJSON := `{"postCreateCommand": "postCreate.sh"}`
		encodedJSON := base64.StdEncoding.EncodeToString([]byte(devcontainerJSON))

		mux.HandleFunc("/repos/owner/repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"type":"file","sha":"devsha","content":"%s","encoding":"base64"}`, encodedJSON)
		})

		mux.HandleFunc("/repos/owner/repo/contents/postCreate.sh", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"type":"file","sha":"scriptsha"}`)
		})

		compositeSHA, found, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatalf("expected found=true")
		}
		expectedSHA := "devcontainer.json:devsha|postCreate.sh:scriptsha"
		if compositeSHA != expectedSHA {
			t.Errorf("expected compositeSHA %q, got %q", expectedSHA, compositeSHA)
		}
	})

	t.Run("404 devcontainer.json returns found=false, err=nil", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		mux.HandleFunc("/repos/owner/repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/repos/owner/repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		compositeSHA, found, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err != nil {
			t.Fatalf("expected err=nil for 404, got %v", err)
		}
		if found {
			t.Fatalf("expected found=false, got compositeSHA=%s", compositeSHA)
		}
	})

	t.Run("403 error on devcontainer.json returns err!=nil", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		mux.HandleFunc("/repos/owner/repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
		})

		_, _, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err == nil {
			t.Fatalf("expected error on 403 fetching devcontainer.json, got nil")
		}
	})

	t.Run("403 error on script returns err!=nil and prevents partial hash", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		devcontainerJSON := `{"postCreateCommand": "postCreate.sh"}`
		encodedJSON := base64.StdEncoding.EncodeToString([]byte(devcontainerJSON))

		mux.HandleFunc("/repos/owner/repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"type":"file","sha":"devsha","content":"%s","encoding":"base64"}`, encodedJSON)
		})

		mux.HandleFunc("/repos/owner/repo/contents/postCreate.sh", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
		})

		_, _, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err == nil {
			t.Fatalf("expected error on 403 fetching script, got nil")
		}
		if !strings.Contains(err.Error(), "postCreate.sh") {
			t.Errorf("expected error to mention script path, got: %v", err)
		}
	})

	t.Run("403 error on fallback script returns err!=nil", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		devcontainerJSON := `{"postCreateCommand": "postCreate.sh"}`
		encodedJSON := base64.StdEncoding.EncodeToString([]byte(devcontainerJSON))

		mux.HandleFunc("/repos/owner/repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"type":"file","sha":"devsha","content":"%s","encoding":"base64"}`, encodedJSON)
		})

		mux.HandleFunc("/repos/owner/repo/contents/postCreate.sh", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		mux.HandleFunc("/repos/owner/repo/contents/.devcontainer/postCreate.sh", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"API rate limit exceeded"}`)
		})

		_, _, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err == nil {
			t.Fatalf("expected error on 403 fetching fallback script, got nil")
		}
		if !strings.Contains(err.Error(), ".devcontainer/postCreate.sh") {
			t.Errorf("expected error to mention fallback script path, got: %v", err)
		}
	})
}

func TestIsScriptCandidate(t *testing.T) {
	tests := []struct {
		token string
		want  bool
	}{
		// Accepted relative script paths
		{token: "./postCreate.sh", want: true},
		{token: "postCreate.sh", want: true},
		{token: ".devcontainer/postCreate.sh", want: true},
		{token: "scripts/setup.py", want: true},
		{token: "scripts/init.bash", want: true},
		{token: "bin/run.zsh", want: true},
		{token: "tools/check.pl", want: true},
		{token: "tools/check.rb", want: true},
		{token: "scripts/build.js", want: true},
		{token: "scripts/build.ts", want: true},

		// Home paths
		{token: "~/.seraphine-automation", want: false},
		{token: "~/.kube", want: false},
		{token: "~/.kube-localhost/.", want: false},
		{token: "~/.kube/", want: false},
		{token: "~/scripts/setup.sh", want: false},

		// Absolute paths
		{token: "/home/vscode/.local/bin/agy", want: false},
		{token: "/opt/arm/arm/runui.py", want: false},
		{token: "/dev/null", want: false},
		{token: "/etc/arm/config/arm.yaml", want: false},

		// Shell variables / expansions
		{token: "${localEnv:HOME}/arm/{config,media,logs}", want: false},
		{token: "${containerWorkspaceFolder}/postCreate.sh", want: false},
		{token: "$HOME/setup.sh", want: false},

		// Redirections & shell metacharacters
		{token: "2>/dev/null", want: false},
		{token: ">/dev/null", want: false},
		{token: "2>&1", want: false},
		{token: "/opt/arm/setup/*", want: false},
		{token: "source=/var/run/dbus", want: false},

		// Multi-word quoted strings (whitespace)
		{token: "mkdir -p /home/arm/media/{completed,raw,transcode} /home/arm/logs && true", want: false},
		{token: "pgrep -f runui.py > /dev/null || nohup python3 /opt/arm/arm/runui.py > /home/arm/logs/armui.log 2>&1 &", want: false},
		{token: "Prepaare for the week", want: false},

		// Non-script relative paths & directory paths
		{token: ".devcontainer/.env.auth", want: false},
		{token: "origin/main", want: false},
		{token: "./cmd/prober", want: false},
		{token: "scripts/", want: false},
		{token: "scripts/.", want: false},
		{token: ".", want: false},
		{token: "..", want: false},
		{token: "../outside.sh", want: false},
		{token: "a/../../outside.sh", want: false},
		{token: ".sh", want: false},

		// URLs, flags, and builtins
		{token: "https://example.com/install.sh", want: false},
		{token: "--dangerously-skip-permissions", want: false},
		{token: "bash", want: false},
		{token: "cat", want: false},
	}

	for _, tc := range tests {
		got := isScriptCandidate(tc.token)
		if got != tc.want {
			t.Errorf("isScriptCandidate(%q) = %v, want %v", tc.token, got, tc.want)
		}
	}
}

func TestExtractScriptsFromJSON(t *testing.T) {
	equalSlices := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	tests := []struct {
		name string
		json string
		want []string
	}{
		{
			name: "initializeCommand redirection only",
			json: `{"initializeCommand": "cat ~/.seraphine-automation > .devcontainer/.env.auth"}`,
			want: nil,
		},
		{
			name: "redirection targets ignored even with .sh extension",
			json: `{"initializeCommand": "cat ~/.seraphine-automation > .devcontainer/generated.sh && echo hi >> scripts/out.sh"}`,
			want: nil,
		},
		{
			name: "gemclust style devcontainer.json",
			json: `{
				"initializeCommand": "cat ~/.seraphine-automation > .devcontainer/.env.auth",
				"postCreateCommand": "./postCreate.sh",
				"postStartCommand": "mkdir -p ~/.kube && cp -a ~/.kube-localhost/. ~/.kube/ 2>/dev/null || true"
			}`,
			want: []string{"postCreate.sh"},
		},
		{
			name: "focus style devcontainer.json",
			json: `{
				"postCreateCommand": "./postCreate.sh",
				"postStartCommand": "tmux has-session -t focus 2>/dev/null || tmux new-session -d -s focus /home/vscode/.local/bin/agy --dangerously-skip-permissions -i \"Prepaare for the week\""
			}`,
			want: []string{"postCreate.sh"},
		},
		{
			name: "brarm style devcontainer.json",
			json: `{
				"initializeCommand": "mkdir -p ${localEnv:HOME}/arm/{config,media,logs}",
				"postCreateCommand": "bash -c 'mkdir -p /home/arm/media/{completed,raw,transcode} /home/arm/logs && [ -f /etc/arm/config/arm.yaml ] || cp -n /opt/arm/setup/* /etc/arm/config/ 2>/dev/null || true'",
				"postStartCommand": "bash -c 'pgrep -f runui.py > /dev/null || nohup python3 /opt/arm/arm/runui.py > /home/arm/logs/armui.log 2>&1 &'"
			}`,
			want: nil,
		},
		{
			name: "redirection followed by chained legitimate script",
			json: `{"postCreateCommand": "echo hi > /dev/null && ./postCreate.sh"}`,
			want: []string{"postCreate.sh"},
		},
		{
			name: "legitimate script with redirection",
			json: `{"postCreateCommand": "./postCreate.sh > /tmp/out.log 2>&1"}`,
			want: []string{"postCreate.sh"},
		},
		{
			name: "array command with legitimate script",
			json: `{"postCreateCommand": ["bash", "./scripts/setup.py", "--verbose"]}`,
			want: []string{"scripts/setup.py"},
		},
		{
			name: "array command with bash -c inline shell script",
			json: `{"postStartCommand": ["bash", "-c", "pgrep -f runui.py > /dev/null || python3 /opt/arm/arm/runui.py"]}`,
			want: nil,
		},
		{
			name: "regex fallback on malformed JSON",
			json: `{
				"image": "mcr.microsoft.com/devcontainers/base:noble",
				"TZ": "America/Los_Angeles",
				"initializeCommand": "cat ~/.seraphine-automation > .devcontainer/.env.auth",
				"postCreateCommand": "./postCreate.sh",
				invalid json trailing
			}`,
			want: []string{"postCreate.sh"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractScriptsFromJSON(tc.json)
			if !equalSlices(got, tc.want) {
				t.Errorf("extractScriptsFromJSON() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetRepoCompositeSHA_NoBogusRequests(t *testing.T) {
	ctx := context.Background()

	t.Run("only requests devcontainer.json and legitimate script", func(t *testing.T) {
		var mu sync.Mutex
		var requestedPaths []string

		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		devcontainerJSON := `{
			"initializeCommand": "cat ~/.seraphine-automation > .devcontainer/.env.auth",
			"postCreateCommand": "./postCreate.sh",
			"postStartCommand": "mkdir -p ~/.kube && cp -a ~/.kube-localhost/. ~/.kube/ 2>/dev/null || true"
		}`
		encodedJSON := base64.StdEncoding.EncodeToString([]byte(devcontainerJSON))

		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requestedPaths = append(requestedPaths, r.URL.Path)
			mu.Unlock()

			switch r.URL.Path {
			case "/repos/owner/repo/contents/.devcontainer/devcontainer.json":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, `{"type":"file","sha":"devsha","content":"%s","encoding":"base64"}`, encodedJSON)
			case "/repos/owner/repo/contents/postCreate.sh":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, `{"type":"file","sha":"scriptsha"}`)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		compositeSHA, found, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatalf("expected found=true")
		}
		expectedSHA := "devcontainer.json:devsha|postCreate.sh:scriptsha"
		if compositeSHA != expectedSHA {
			t.Errorf("expected compositeSHA %q, got %q", expectedSHA, compositeSHA)
		}

		expectedRequests := []string{
			"/repos/owner/repo/contents/.devcontainer/devcontainer.json",
			"/repos/owner/repo/contents/postCreate.sh",
		}
		if len(requestedPaths) != len(expectedRequests) {
			t.Fatalf("expected %d requests %v, got %d requests %v", len(expectedRequests), expectedRequests, len(requestedPaths), requestedPaths)
		}
		for i, wantPath := range expectedRequests {
			if requestedPaths[i] != wantPath {
				t.Errorf("request[%d] = %q, want %q", i, requestedPaths[i], wantPath)
			}
		}
	})

	t.Run("missing .devcontainer/missing.sh does not double-prefix .devcontainer", func(t *testing.T) {
		var mu sync.Mutex
		var requestedPaths []string

		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		devcontainerJSON := `{"postCreateCommand": ".devcontainer/missing.sh"}`
		encodedJSON := base64.StdEncoding.EncodeToString([]byte(devcontainerJSON))

		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requestedPaths = append(requestedPaths, r.URL.Path)
			mu.Unlock()

			if r.URL.Path == "/repos/owner/repo/contents/.devcontainer/devcontainer.json" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				fmt.Fprintf(w, `{"type":"file","sha":"devsha","content":"%s","encoding":"base64"}`, encodedJSON)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})

		compositeSHA, found, err := getRepoCompositeSHA(ctx, client, "owner/repo", "main")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !found {
			t.Fatalf("expected found=true")
		}
		if compositeSHA != "devcontainer.json:devsha" {
			t.Errorf("expected compositeSHA %q, got %q", "devcontainer.json:devsha", compositeSHA)
		}

		expectedRequests := []string{
			"/repos/owner/repo/contents/.devcontainer/devcontainer.json",
			"/repos/owner/repo/contents/.devcontainer/missing.sh",
		}
		if len(requestedPaths) != len(expectedRequests) {
			t.Fatalf("expected %d requests %v, got %d requests %v", len(expectedRequests), expectedRequests, len(requestedPaths), requestedPaths)
		}
		for i, wantPath := range expectedRequests {
			if requestedPaths[i] != wantPath {
				t.Errorf("request[%d] = %q, want %q", i, requestedPaths[i], wantPath)
			}
		}
	})
}

func TestFindPeerIssueContainers(t *testing.T) {
	workspaces := []DevpodWorkspace{
		{ID: "devcontainer-manager-100"},
		{ID: "devcontainer-manager-101"},
		{ID: "devcontainer-manager-102"},
		{ID: "devcontainer-manager"},
		{ID: "devcontainer-manager-notanumber"},
		{ID: "other-repo-100"},
		{ID: "devcontainer-manager-extra-200"},
	}

	targetID := "devcontainer-manager-101"
	projectID := "devcontainer-manager"

	peers := findPeerIssueContainers(workspaces, targetID, projectID)

	expected := []string{"devcontainer-manager-100", "devcontainer-manager-102"}
	if len(peers) != len(expected) {
		t.Fatalf("expected %d peers %v, got %d %v", len(expected), expected, len(peers), peers)
	}
	for i, peer := range peers {
		if peer != expected[i] {
			t.Errorf("expected peer %d to be %s, got %s", i, expected[i], peer)
		}
	}
}

func TestNotifyPeerContainers_ActivePeer(t *testing.T) {
	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()
		return []byte("success"), nil
	}

	peers := []string{"repo-101"}
	running := map[string]bool{
		"repo-101": true,
	}

	notifyPeerContainers(context.Background(), "owner/repo", peers, running, 99)

	mu.Lock()
	defer mu.Unlock()

	var sentKeysTo101 bool
	var devpodUpCalled bool
	var devpodStopCalled bool
	for _, cmd := range capturedCommands {
		cmdStr := strings.Join(cmd, " ")
		if strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "repo-101") && strings.Contains(cmdStr, "Issue #99 has been updated, please refresh") {
			sentKeysTo101 = true
		}
		if strings.Contains(cmdStr, "devpod up") {
			devpodUpCalled = true
		}
		if strings.Contains(cmdStr, "devpod stop") {
			devpodStopCalled = true
		}
	}

	if !sentKeysTo101 {
		t.Errorf("expected tmux send-keys to be called for active peer repo-101 with update prompt, but was not")
	}
	if devpodUpCalled {
		t.Errorf("expected devpod up NOT to be called for active peer repo-101, but it was")
	}
	if devpodStopCalled {
		t.Errorf("expected devpod stop NOT to be called for active peer repo-101, but it was")
	}
}

func TestNotifyPeerContainers_AsleepPeer(t *testing.T) {
	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 100 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()
		return []byte("success"), nil
	}

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	var issueGetCalled bool
	mux.HandleFunc("/repos/owner/repo/issues/102", func(w http.ResponseWriter, r *http.Request) {
		issueGetCalled = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 102, "state": "open", "labels": [{"name": "container-asleep"}]}`)
	})

	peers := []string{"repo-102"}
	running := map[string]bool{
		"repo-102": false,
	}

	notifyPeerContainers(context.Background(), "owner/repo", peers, running, 99)

	mu.Lock()
	defer mu.Unlock()

	var wakeIdx, promptIdx, stopIdx int = -1, -1, -1
	for idx, cmd := range capturedCommands {
		cmdStr := strings.Join(cmd, " ")
		if strings.Contains(cmdStr, "devpod up repo-102 --ide none") {
			wakeIdx = idx
		}
		if strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "Issue #99 has been updated, please refresh") {
			promptIdx = idx
		}
		if strings.Contains(cmdStr, "devpod stop repo-102") {
			stopIdx = idx
		}
	}

	if wakeIdx == -1 {
		t.Errorf("expected wake command (devpod up repo-102 --ide none), but was not called")
	}
	if promptIdx == -1 {
		t.Errorf("expected prompt injection (tmux send-keys with 'Issue #99 has been updated, please refresh'), but was not called")
	}
	if stopIdx == -1 {
		t.Errorf("expected re-stop command (devpod stop repo-102), but was not called")
	}

	if wakeIdx != -1 && promptIdx != -1 && stopIdx != -1 {
		if !(wakeIdx < promptIdx && promptIdx < stopIdx) {
			t.Errorf("expected sequence wake < prompt < stop, got wakeIdx=%d, promptIdx=%d, stopIdx=%d", wakeIdx, promptIdx, stopIdx)
		}
	}

	if !issueGetCalled {
		t.Errorf("expected label preservation check for issue 102, but issue was not fetched")
	}
}

func TestNotifyPeerContainers_ErrorResilience(t *testing.T) {
	oldInterval := pollingInterval
	oldTimeout := pollingTimeout
	pollingInterval = 1 * time.Millisecond
	pollingTimeout = 20 * time.Millisecond
	defer func() {
		pollingInterval = oldInterval
		pollingTimeout = oldTimeout
	}()

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()

		cmdStr := strings.Join(append([]string{name}, args...), " ")
		if strings.Contains(cmdStr, "up repo-101") {
			return []byte("simulated wake error"), errors.New("simulated wake error")
		}
		if strings.Contains(cmdStr, "tmux has-session") && strings.Contains(cmdStr, "repo-102") {
			return []byte("simulated tmux polling error"), errors.New("simulated tmux error")
		}
		return []byte("success"), nil
	}

	peers := []string{"repo-101", "repo-102", "repo-103"}
	running := map[string]bool{
		"repo-101": false, // wake fails
		"repo-102": false, // tmux polling fails
		"repo-103": false, // succeeds
	}

	notifyPeerContainers(context.Background(), "owner/repo", peers, running, 99)

	mu.Lock()
	defer mu.Unlock()

	var repo103Woken, repo103Injected, repo103Stopped bool
	var repo102Stopped bool
	for _, cmd := range capturedCommands {
		cmdStr := strings.Join(cmd, " ")
		if strings.Contains(cmdStr, "up repo-103") {
			repo103Woken = true
		}
		if strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "repo-103") {
			repo103Injected = true
		}
		if strings.Contains(cmdStr, "devpod stop repo-103") {
			repo103Stopped = true
		}
		if strings.Contains(cmdStr, "devpod stop repo-102") {
			repo102Stopped = true
		}
	}

	if !repo103Woken || !repo103Injected || !repo103Stopped {
		t.Errorf("expected repo-103 to be woken, injected, and stopped despite earlier failures; got woken=%v, injected=%v, stopped=%v", repo103Woken, repo103Injected, repo103Stopped)
	}
	if !repo102Stopped {
		t.Errorf("expected repo-102 to be stopped even when tmux polling fails, but it was not")
	}
}

func TestCleanup_DispatchesPeerNotifications(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()

		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-4"}, {"id": "test-repo-5"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-4|sh.loft.devpod.workspace.id=test-repo-4\ntest-repo-5|sh.loft.devpod.workspace.id=test-repo-5\n"), nil
		}
		return []byte("success"), nil
	}

	// Mock GitHub API: Issue 4 is closed
	mux.HandleFunc("/repos/test-owner/test-repo/issues/4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 4, "state": "closed", "updated_at": "2026-05-31T12:00:00Z", "labels": []}`)
	})
	// Issue 5 is open
	mux.HandleFunc("/repos/test-owner/test-repo/issues/5", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 5, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "seraphine-ready-to-implement"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	var deleteCalledFor4 bool
	var peerNotificationSentFor5 bool
	for _, cmd := range capturedCommands {
		cmdStr := strings.Join(cmd, " ")
		if cmd[0] == devpodExe && len(cmd) > 2 && cmd[1] == "delete" && cmd[2] == "test-repo-4" {
			deleteCalledFor4 = true
		}
		if strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "test-repo-5") && strings.Contains(cmdStr, "Issue #4 has been updated, please refresh") {
			peerNotificationSentFor5 = true
		}
	}

	if !deleteCalledFor4 {
		t.Errorf("expected container test-repo-4 to be deleted")
	}
	if !peerNotificationSentFor5 {
		t.Errorf("expected peer notification to be dispatched to active peer test-repo-5 upon issue 4 closure")
	}
}

func TestRun_ExtraCleanupPreservesDaemonAndLocalFolderWorkspaces(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no gh client")
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()

		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[
				{"id": "test-repo", "source": {"gitRepository": "git@github.com:test-owner/test-repo"}},
				{"id": "hometheatre-daemon", "source": {"localFolder": "/home/user/hometheatre"}},
				{"id": "other-daemon", "source": {"gitRepository": "git@github.com:test-owner/other"}},
				{"id": "local-workspace", "source": {"localFolder": "/opt/local-workspace"}},
				{"id": "unlisted-repo", "source": {"gitRepository": "git@github.com:test-owner/unlisted-repo"}}
			]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte(
				"test-repo|sh.loft.devpod.workspace.id=test-repo\n" +
					"hometheatre-daemon|sh.loft.devpod.workspace.id=hometheatre-daemon\n" +
					"other-daemon|sh.loft.devpod.workspace.id=other-daemon\n" +
					"local-workspace|sh.loft.devpod.workspace.id=local-workspace\n" +
					"unlisted-repo|sh.loft.devpod.workspace.id=unlisted-repo\n",
			), nil
		}
		return []byte("success"), nil
	}

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	err = run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	stopped := make(map[string]bool)
	deleted := make(map[string]bool)
	for _, cmd := range capturedCommands {
		if len(cmd) >= 3 && cmd[0] == devpodExe {
			switch cmd[1] {
			case "stop":
				stopped[cmd[2]] = true
			case "delete":
				deleted[cmd[2]] = true
			}
		}
	}

	for _, preservedID := range []string{"test-repo", "hometheatre-daemon", "other-daemon", "local-workspace"} {
		if stopped[preservedID] {
			t.Errorf("expected workspace %s NOT to be stopped during extra cleanup, but it was", preservedID)
		}
		if deleted[preservedID] {
			t.Errorf("expected workspace %s NOT to be deleted during extra cleanup, but it was", preservedID)
		}
	}

	if !stopped["unlisted-repo"] {
		t.Errorf("expected unlisted-repo to be stopped during extra cleanup, but it was not")
	}
	if !deleted["unlisted-repo"] {
		t.Errorf("expected unlisted-repo to be deleted during extra cleanup, but it was not")
	}
}

func TestFindPeerIssueContainersExcluding(t *testing.T) {
	workspaces := []DevpodWorkspace{
		{ID: "devcontainer-manager-100"},
		{ID: "devcontainer-manager-101"},
		{ID: "devcontainer-manager-102"},
		{ID: "devcontainer-manager"},
		{ID: "devcontainer-manager-notanumber"},
		{ID: "other-repo-100"},
		{ID: "devcontainer-manager-extra-200"},
	}

	peers := findPeerIssueContainersExcluding(
		workspaces,
		"devcontainer-manager-101",
		"devcontainer-manager",
		map[string]bool{"devcontainer-manager-102": true},
	)

	expected := []string{"devcontainer-manager-100"}
	if len(peers) != len(expected) {
		t.Fatalf("expected %d peers %v, got %d %v", len(expected), expected, len(peers), peers)
	}
	for i, peer := range peers {
		if peer != expected[i] {
			t.Errorf("expected peer %d to be %s, got %s", i, expected[i], peer)
		}
	}
}

func TestGetIssueWithRetry_AndAdjustIssueLabels(t *testing.T) {
	t.Run("retries 429 and succeeds", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var calls int32
		mux.HandleFunc("/repos/owner/repo/issues/42", func(w http.ResponseWriter, r *http.Request) {
			attempt := atomic.AddInt32(&calls, 1)
			if attempt < 3 {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"message":"rate limit exceeded"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"number": 42, "state": "open"}`)
		})

		issue, _, err := getIssueWithRetry(context.Background(), client, "owner", "repo", 42)
		if err != nil {
			t.Fatalf("expected getIssueWithRetry to succeed on attempt 3, got error: %v", err)
		}
		if issue == nil || issue.GetNumber() != 42 {
			t.Fatalf("expected issue #42, got %+v", issue)
		}
		if got := atomic.LoadInt32(&calls); got != 3 {
			t.Errorf("expected 3 attempts, got %d", got)
		}
	})

	t.Run("does not retry 500", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var calls int32
		mux.HandleFunc("/repos/owner/repo/issues/43", func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&calls, 1)
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"internal error"}`)
		})

		_, _, err := getIssueWithRetry(context.Background(), client, "owner", "repo", 43)
		if err == nil {
			t.Fatalf("expected error on 500, got nil")
		}
		if got := atomic.LoadInt32(&calls); got != 1 {
			t.Errorf("expected exactly 1 request without retries, got %d", got)
		}
	})

	t.Run("adjustIssueLabels retries issue fetch", func(t *testing.T) {
		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var getCalls int32
		var removedCreating bool
		var addedReady bool
		mux.HandleFunc("/repos/owner/repo/issues/44", func(w http.ResponseWriter, r *http.Request) {
			attempt := atomic.AddInt32(&getCalls, 1)
			if attempt == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"message":"rate limit exceeded"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"number": 44, "state": "open", "labels": [{"name": "container-creating"}]}`)
		})
		mux.HandleFunc("/repos/owner/repo/issues/44/labels/container-creating", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				removedCreating = true
				w.WriteHeader(http.StatusOK)
			}
		})
		mux.HandleFunc("/repos/owner/repo/issues/44/labels", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				var labels []string
				json.NewDecoder(r.Body).Decode(&labels)
				for _, l := range labels {
					if l == "container-ready" {
						addedReady = true
					}
				}
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, `[]`)
			}
		})

		adjustIssueLabels(context.Background(), client, "owner", "repo", 44, "container-ready", []string{"container-creating"}, "test retry")

		if got := atomic.LoadInt32(&getCalls); got != 2 {
			t.Errorf("expected 2 GET attempts in adjustIssueLabels, got %d", got)
		}
		if !removedCreating {
			t.Errorf("expected label container-creating to be removed")
		}
		if !addedReady {
			t.Errorf("expected label container-ready to be added")
		}
	})
}

func TestRun_ReusesFetchedIssueStateAcrossHibernationAndCleanup(t *testing.T) {
	oldGetConfigDir := getConfigDir
	tempDir := t.TempDir()
	getConfigDir = func() string { return tempDir }
	defer func() { getConfigDir = oldGetConfigDir }()

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	originalListProvider := listOpenIssuesProvider
	defer func() { listOpenIssuesProvider = originalListProvider }()
	listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
		num := 5
		title := "Open issue 5"
		lbl := "seraphine-bug"
		login := "brotherlogic-automation"
		return []*github.Issue{
			{
				Number:    &num,
				Title:     &title,
				Labels:    []*github.Label{{Name: &lbl}},
				Assignee:  &github.User{Login: &login},
				Assignees: []*github.User{{Login: &login}},
			},
		}, nil
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-4"}, {"id": "test-repo-5"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-4|sh.loft.devpod.workspace.id=test-repo-4\ntest-repo-5|sh.loft.devpod.workspace.id=test-repo-5\n"), nil
		}
		return []byte("success"), nil
	}

	var issue4Calls, issue5Calls int32
	mux.HandleFunc("/repos/test-owner/test-repo/issues/4", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			atomic.AddInt32(&issue4Calls, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 4, "state": "closed", "updated_at": "2026-05-31T12:00:00Z", "labels": []}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/5", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			atomic.AddInt32(&issue5Calls, 1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 5, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "seraphine-bug"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := atomic.LoadInt32(&issue4Calls); got != 1 {
		t.Errorf("expected GET issues/4 to be called exactly once, got %d", got)
	}
	if got := atomic.LoadInt32(&issue5Calls); got != 1 {
		t.Errorf("expected GET issues/5 to be called exactly once, got %d", got)
	}
}

func TestRun_CleanupExcludesOtherClosedSiblingsFromPeerNotifications(t *testing.T) {
	oldGetConfigDir := getConfigDir
	tempDir := t.TempDir()
	getConfigDir = func() string { return tempDir }
	defer func() { getConfigDir = oldGetConfigDir }()

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	originalListProvider := listOpenIssuesProvider
	defer func() { listOpenIssuesProvider = originalListProvider }()
	listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
		num := 10
		title := "Open issue 10"
		lbl := "seraphine-bug"
		login := "brotherlogic-automation"
		return []*github.Issue{
			{
				Number:    &num,
				Title:     &title,
				Labels:    []*github.Label{{Name: &lbl}},
				Assignee:  &github.User{Login: &login},
				Assignees: []*github.User{{Login: &login}},
			},
		}, nil
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()

		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-7"}, {"id": "test-repo-8"}, {"id": "test-repo-9"}, {"id": "test-repo-10"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte(
				"test-repo|sh.loft.devpod.workspace.id=test-repo\n" +
					"test-repo-7|sh.loft.devpod.workspace.id=test-repo-7\n" +
					"test-repo-8|sh.loft.devpod.workspace.id=test-repo-8\n" +
					"test-repo-9|sh.loft.devpod.workspace.id=test-repo-9\n" +
					"test-repo-10|sh.loft.devpod.workspace.id=test-repo-10\n",
			), nil
		}
		return []byte("success"), nil
	}

	for _, closedNum := range []int{7, 8, 9} {
		n := closedNum
		mux.HandleFunc(fmt.Sprintf("/repos/test-owner/test-repo/issues/%d", n), func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, `{"number": %d, "state": "closed", "updated_at": "2026-05-31T12:00:00Z", "labels": []}`, n)
		})
	}
	mux.HandleFunc("/repos/test-owner/test-repo/issues/10", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 10, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "seraphine-bug"}]}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	stopped := make(map[string]bool)
	deleted := make(map[string]bool)
	notified10 := make(map[int]bool)
	notifiedClosed := make(map[string]bool)

	for _, cmd := range capturedCommands {
		if len(cmd) >= 3 && cmd[0] == devpodExe {
			switch cmd[1] {
			case "stop":
				stopped[cmd[2]] = true
			case "delete":
				deleted[cmd[2]] = true
			case "ssh":
				cmdStr := strings.Join(cmd, " ")
				if strings.Contains(cmdStr, "tmux send-keys") {
					target := cmd[2]
					if target == "test-repo-7" || target == "test-repo-8" || target == "test-repo-9" {
						notifiedClosed[target] = true
					}
					if target == "test-repo-10" {
						for _, n := range []int{7, 8, 9} {
							if strings.Contains(cmdStr, fmt.Sprintf("Issue #%d has been updated, please refresh", n)) {
								notified10[n] = true
							}
						}
					}
				}
			}
		}
	}

	for _, id := range []string{"test-repo-7", "test-repo-8", "test-repo-9"} {
		if !stopped[id] {
			t.Errorf("expected %s to be stopped", id)
		}
		if !deleted[id] {
			t.Errorf("expected %s to be deleted", id)
		}
		if notifiedClosed[id] {
			t.Errorf("expected closed sibling %s NOT to receive peer notification", id)
		}
	}
	for _, n := range []int{7, 8, 9} {
		if !notified10[n] {
			t.Errorf("expected test-repo-10 to receive notification for issue #%d", n)
		}
	}
}

func TestRun_ExtraCleanupFallthroughStillNotifiesPeers(t *testing.T) {
	t.Run("Issues.Get non-404 failure fallthrough", func(t *testing.T) {
		oldGetConfigDir := getConfigDir
		tempDir := t.TempDir()
		getConfigDir = func() string { return tempDir }
		defer func() { getConfigDir = oldGetConfigDir }()

		tmpFile, err := os.CreateTemp("", "container_list_*")
		if err != nil {
			t.Fatalf("failed to create temp file: %v", err)
		}
		defer os.Remove(tmpFile.Name())

		if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
			t.Fatalf("failed to write to temp file: %v", err)
		}
		tmpFile.Close()

		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		originalProvider := gitHubClientProvider
		defer func() { gitHubClientProvider = originalProvider }()
		gitHubClientProvider = func() (*github.Client, error) {
			return client, nil
		}

		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			num := 10
			title := "Open issue 10"
			lbl := "seraphine-bug"
			login := "brotherlogic-automation"
			return []*github.Issue{
				{
					Number:    &num,
					Title:     &title,
					Labels:    []*github.Label{{Name: &lbl}},
					Assignee:  &github.User{Login: &login},
					Assignees: []*github.User{{Login: &login}},
				},
			}, nil
		}

		originalCommandRunner := commandRunner
		defer func() { commandRunner = originalCommandRunner }()

		var capturedCommands [][]string
		var mu sync.Mutex
		commandRunner = func(name string, args ...string) ([]byte, error) {
			mu.Lock()
			capturedCommands = append(capturedCommands, append([]string{name}, args...))
			mu.Unlock()

			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				return []byte(`[{"id": "test-repo"}, {"id": "test-repo-7"}, {"id": "test-repo-10"}]`), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return []byte(
					"test-repo|sh.loft.devpod.workspace.id=test-repo\n" +
						"test-repo-7|sh.loft.devpod.workspace.id=test-repo-7\n" +
						"test-repo-10|sh.loft.devpod.workspace.id=test-repo-10\n",
				), nil
			}
			return []byte("success"), nil
		}

		mux.HandleFunc("/repos/test-owner/test-repo/issues/7", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"server error"}`)
		})
		mux.HandleFunc("/repos/test-owner/test-repo/issues/10", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"number": 10, "state": "open", "updated_at": "2026-05-31T12:00:00Z", "labels": [{"name": "seraphine-bug"}]}`)
		})
		mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		cfg := &config{
			once:               true,
			containerList:      tmpFile.Name(),
			maxIssueContainers: 5,
		}

		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()

		var stopped7, deleted7, stopped10, deleted10, notified10 bool
		for _, cmd := range capturedCommands {
			if len(cmd) >= 3 && cmd[0] == devpodExe {
				switch cmd[1] {
				case "stop":
					if cmd[2] == "test-repo-7" {
						stopped7 = true
					}
					if cmd[2] == "test-repo-10" {
						stopped10 = true
					}
				case "delete":
					if cmd[2] == "test-repo-7" {
						deleted7 = true
					}
					if cmd[2] == "test-repo-10" {
						deleted10 = true
					}
				case "ssh":
					cmdStr := strings.Join(cmd, " ")
					if cmd[2] == "test-repo-10" && strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "Issue #7 has been updated, please refresh") {
						notified10 = true
					}
				}
			}
		}

		if !stopped7 || !deleted7 {
			t.Errorf("expected test-repo-7 to be stopped and deleted via extra cleanup, got stopped=%v deleted=%v", stopped7, deleted7)
		}
		if stopped10 || deleted10 {
			t.Errorf("expected test-repo-10 NOT to be stopped or deleted, got stopped=%v deleted=%v", stopped10, deleted10)
		}
		if !notified10 {
			t.Errorf("expected test-repo-10 to be notified about issue #7 during extra cleanup")
		}
	})

	t.Run("listDevpodWorkspaces failure at Hibernation/Cleanup fallthrough", func(t *testing.T) {
		oldGetConfigDir := getConfigDir
		tempDir := t.TempDir()
		getConfigDir = func() string { return tempDir }
		defer func() { getConfigDir = oldGetConfigDir }()

		tmpFile, err := os.CreateTemp("", "container_list_*")
		if err != nil {
			t.Fatalf("failed to create temp file: %v", err)
		}
		defer os.Remove(tmpFile.Name())

		if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
			t.Fatalf("failed to write to temp file: %v", err)
		}
		tmpFile.Close()

		mux := http.NewServeMux()
		server := httptest.NewServer(mux)
		defer server.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(server.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		originalProvider := gitHubClientProvider
		defer func() { gitHubClientProvider = originalProvider }()
		gitHubClientProvider = func() (*github.Client, error) {
			return client, nil
		}

		originalListProvider := listOpenIssuesProvider
		defer func() { listOpenIssuesProvider = originalListProvider }()
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			num := 10
			title := "Open issue 10"
			lbl := "seraphine-bug"
			login := "brotherlogic-automation"
			return []*github.Issue{
				{
					Number:    &num,
					Title:     &title,
					Labels:    []*github.Label{{Name: &lbl}},
					Assignee:  &github.User{Login: &login},
					Assignees: []*github.User{{Login: &login}},
				},
			}, nil
		}

		originalCommandRunner := commandRunner
		defer func() { commandRunner = originalCommandRunner }()

		var capturedCommands [][]string
		var devpodListCalls int32
		var mu sync.Mutex
		commandRunner = func(name string, args ...string) ([]byte, error) {
			mu.Lock()
			capturedCommands = append(capturedCommands, append([]string{name}, args...))
			mu.Unlock()

			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				callNum := atomic.AddInt32(&devpodListCalls, 1)
				if callNum == 2 {
					return []byte("transient devpod list error"), errors.New("transient devpod list error")
				}
				return []byte(`[{"id": "test-repo"}, {"id": "test-repo-7"}, {"id": "test-repo-8"}, {"id": "test-repo-10"}]`), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return []byte(
					"test-repo|sh.loft.devpod.workspace.id=test-repo\n" +
						"test-repo-7|sh.loft.devpod.workspace.id=test-repo-7\n" +
						"test-repo-8|sh.loft.devpod.workspace.id=test-repo-8\n" +
						"test-repo-10|sh.loft.devpod.workspace.id=test-repo-10\n",
				), nil
			}
			return []byte("success"), nil
		}

		mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		cfg := &config{
			once:               true,
			containerList:      tmpFile.Name(),
			maxIssueContainers: 5,
		}

		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()

		stopped := make(map[string]bool)
		deleted := make(map[string]bool)
		notified10 := make(map[int]bool)
		notifiedDeleted := make(map[string]bool)

		for _, cmd := range capturedCommands {
			if len(cmd) >= 3 && cmd[0] == devpodExe {
				switch cmd[1] {
				case "stop":
					stopped[cmd[2]] = true
				case "delete":
					deleted[cmd[2]] = true
				case "ssh":
					cmdStr := strings.Join(cmd, " ")
					if strings.Contains(cmdStr, "tmux send-keys") {
						target := cmd[2]
						if target == "test-repo-7" || target == "test-repo-8" {
							notifiedDeleted[target] = true
						}
						if target == "test-repo-10" {
							for _, n := range []int{7, 8} {
								if strings.Contains(cmdStr, fmt.Sprintf("Issue #%d has been updated, please refresh", n)) {
									notified10[n] = true
								}
							}
						}
					}
				}
			}
		}

		for _, id := range []string{"test-repo-7", "test-repo-8"} {
			if !stopped[id] || !deleted[id] {
				t.Errorf("expected %s to be stopped and deleted via extra cleanup, got stopped=%v deleted=%v", id, stopped[id], deleted[id])
			}
			if notifiedDeleted[id] {
				t.Errorf("expected deleted sibling %s NOT to receive peer notification", id)
			}
		}
		if stopped["test-repo-10"] || deleted["test-repo-10"] {
			t.Errorf("expected test-repo-10 NOT to be stopped or deleted")
		}
		for _, n := range []int{7, 8} {
			if !notified10[n] {
				t.Errorf("expected test-repo-10 to receive notification for issue #%d during extra cleanup", n)
			}
		}
	})
}


func TestCleanup_ExtractsTokenUsageBeforeStoppingContainer(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	client := github.NewClient(nil)
	u, _ := url.Parse(server.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return client, nil
	}

	var commentPosted bool
	var commentBody string
	var commentMu sync.Mutex
	mux.HandleFunc("/repos/test-owner/test-repo/issues/4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"number": 4, "state": "closed", "updated_at": "2026-05-31T12:00:00Z", "labels": []}`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues/4/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var comment struct {
				Body string `json:"body"`
			}
			json.NewDecoder(r.Body).Decode(&comment)
			commentMu.Lock()
			commentPosted = true
			commentBody = comment.Body
			commentMu.Unlock()
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id": 999}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/.devcontainer/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/contents/devcontainer.json", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/repos/test-owner/test-repo/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var deleted4 bool
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		if name == devpodExe && len(args) >= 2 && args[0] == "delete" && args[1] == "test-repo-4" {
			deleted4 = true
		}
		isDeleted4 := deleted4
		mu.Unlock()

		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			if isDeleted4 {
				return []byte(`[{"id": "test-repo"}]`), nil
			}
			return []byte(`[{"id": "test-repo"}, {"id": "test-repo-4"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("test-repo|sh.loft.devpod.workspace.id=test-repo\ntest-repo-4|sh.loft.devpod.workspace.id=test-repo-4\n"), nil
		}
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[1] == "test-repo-4" && strings.Contains(args[3], "/tmp/token_usage.json") {
			return []byte(`{"total_tokens": 4200}`), nil
		}
		return []byte("success"), nil
	}

	containerID := "test-repo-4"
	globalCache.Update(containerID, &proto.DevcontainerConfig{
		Id: containerID,
		Request: &proto.UpRequest{
			Repo: "test-owner/test-repo",
			Identifier: &proto.Identifier{
				Id: &proto.Identifier_IssueNumber{IssueNumber: 4},
			},
		},
	})
	defer globalCache.Delete(containerID)

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	var sshCount int
	sshIdx, stopIdx, deleteIdx := -1, -1, -1
	for idx, cmd := range capturedCommands {
		if cmd[0] != devpodExe || len(cmd) < 3 {
			continue
		}
		if cmd[1] == "ssh" && cmd[2] == containerID && len(cmd) >= 5 && strings.Contains(cmd[4], "/tmp/token_usage.json") {
			sshCount++
			if sshIdx == -1 {
				sshIdx = idx
			}
		}
		if cmd[1] == "stop" && cmd[2] == containerID && stopIdx == -1 {
			stopIdx = idx
		}
		if cmd[1] == "delete" && cmd[2] == containerID && deleteIdx == -1 {
			deleteIdx = idx
		}
	}

	if sshCount != 1 {
		t.Fatalf("expected exactly 1 token extraction ssh command for %s, got %d", containerID, sshCount)
	}
	if sshIdx == -1 || stopIdx == -1 || deleteIdx == -1 {
		t.Fatalf("expected ssh, stop, and delete commands for %s, got sshIdx=%d stopIdx=%d deleteIdx=%d", containerID, sshIdx, stopIdx, deleteIdx)
	}
	if !(sshIdx < stopIdx && stopIdx < deleteIdx) {
		t.Errorf("expected strict order ssh < stop < delete, got sshIdx=%d stopIdx=%d deleteIdx=%d", sshIdx, stopIdx, deleteIdx)
	}

	commentMu.Lock()
	defer commentMu.Unlock()
	if !commentPosted {
		t.Errorf("expected token usage comment to be posted to issue #4")
	}
	if !strings.Contains(commentBody, "4200") || !strings.Contains(commentBody, "EXTRACTION_SUCCESS") {
		t.Errorf("expected comment body to contain 4200 and EXTRACTION_SUCCESS, got %q", commentBody)
	}

	if _, exists := globalCache.Get(containerID); exists {
		t.Errorf("expected %s to be deleted from globalCache", containerID)
	}
}

func TestExtraCleanup_ExtractsTokenUsageBeforeStoppingContainer(t *testing.T) {
	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString("test-owner/test-repo\n"); err != nil {
		t.Fatalf("failed to write to temp file: %v", err)
	}
	tmpFile.Close()

	originalProvider := gitHubClientProvider
	defer func() { gitHubClientProvider = originalProvider }()
	gitHubClientProvider = func() (*github.Client, error) {
		return nil, fmt.Errorf("no gh client")
	}

	originalCommandRunner := commandRunner
	defer func() { commandRunner = originalCommandRunner }()

	var capturedCommands [][]string
	var mu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		capturedCommands = append(capturedCommands, append([]string{name}, args...))
		mu.Unlock()

		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[
				{"id": "test-repo", "source": {"gitRepository": "git@github.com:test-owner/test-repo"}},
				{"id": "unlisted-repo", "source": {"gitRepository": "git@github.com:test-owner/unlisted-repo"}}
			]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte(
				"test-repo|sh.loft.devpod.workspace.id=test-repo\n" +
					"unlisted-repo|sh.loft.devpod.workspace.id=unlisted-repo\n",
			), nil
		}
		if name == devpodExe && len(args) >= 4 && args[0] == "ssh" && args[1] == "unlisted-repo" && strings.Contains(args[3], "/tmp/token_usage.json") {
			return []byte(`{"total_tokens": 100}`), nil
		}
		return []byte("success"), nil
	}

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	var sshCount int
	sshIdx, stopIdx, deleteIdx := -1, -1, -1
	for idx, cmd := range capturedCommands {
		if cmd[0] != devpodExe || len(cmd) < 3 {
			continue
		}
		if cmd[1] == "ssh" && cmd[2] == "unlisted-repo" && len(cmd) >= 5 && strings.Contains(cmd[4], "/tmp/token_usage.json") {
			sshCount++
			if sshIdx == -1 {
				sshIdx = idx
			}
		}
		if cmd[1] == "stop" && cmd[2] == "unlisted-repo" && stopIdx == -1 {
			stopIdx = idx
		}
		if cmd[1] == "delete" && cmd[2] == "unlisted-repo" && deleteIdx == -1 {
			deleteIdx = idx
		}
	}

	if sshCount != 1 {
		t.Fatalf("expected exactly 1 token extraction ssh command for unlisted-repo, got %d", sshCount)
	}
	if sshIdx == -1 || stopIdx == -1 || deleteIdx == -1 {
		t.Fatalf("expected ssh, stop, and delete commands for unlisted-repo, got sshIdx=%d stopIdx=%d deleteIdx=%d", sshIdx, stopIdx, deleteIdx)
	}
	if !(sshIdx < stopIdx && stopIdx < deleteIdx) {
		t.Errorf("expected strict order ssh < stop < delete, got sshIdx=%d stopIdx=%d deleteIdx=%d", sshIdx, stopIdx, deleteIdx)
	}
}

func TestNotifyPeerContainers_ActivePeer_RetriesTransientErrors(t *testing.T) {
	restoreRetryDefaults := func() func() {
		origMaxAttempts := peerNotifyMaxAttempts
		origInitialBackoff := peerNotifyInitialBackoff
		origMaxBackoff := peerNotifyMaxBackoff
		return func() {
			peerNotifyMaxAttempts = origMaxAttempts
			peerNotifyInitialBackoff = origInitialBackoff
			peerNotifyMaxBackoff = origMaxBackoff
		}
	}

	t.Run("retries transient findPeerTmuxSession failure", func(t *testing.T) {
		defer restoreRetryDefaults()()
		peerNotifyMaxAttempts = 4
		peerNotifyInitialBackoff = 1 * time.Millisecond
		peerNotifyMaxBackoff = 5 * time.Millisecond

		originalCommandRunner := commandRunner
		defer func() { commandRunner = originalCommandRunner }()

		var hasSessionCalls int
		var sendKeysCalls int
		var mu sync.Mutex
		commandRunner = func(name string, args ...string) ([]byte, error) {
			cmdStr := strings.Join(append([]string{name}, args...), " ")
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(cmdStr, "tmux has-session") && strings.Contains(cmdStr, "repo-101") {
				hasSessionCalls++
				// findPeerTmuxSession checks repo-101 and fallback repo per attempt (2 calls per attempt)
				if hasSessionCalls <= 4 {
					return []byte("transient ssh error"), errors.New("transient ssh error")
				}
				return []byte("ok"), nil
			}
			if strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "repo-101") && strings.Contains(cmdStr, "Issue #99 has been updated, please refresh") {
				sendKeysCalls++
				return []byte("ok"), nil
			}
			return []byte("ok"), nil
		}

		notifyPeerContainers(context.Background(), "owner/repo", []string{"repo-101"}, map[string]bool{"repo-101": true}, 99)

		mu.Lock()
		defer mu.Unlock()
		if sendKeysCalls != 1 {
			t.Errorf("expected tmux send-keys to succeed after transient findPeerTmuxSession retries, got sendKeysCalls=%d (hasSessionCalls=%d)", sendKeysCalls, hasSessionCalls)
		}
	})

	t.Run("retries transient tmux send-keys failure", func(t *testing.T) {
		defer restoreRetryDefaults()()
		peerNotifyMaxAttempts = 4
		peerNotifyInitialBackoff = 1 * time.Millisecond
		peerNotifyMaxBackoff = 5 * time.Millisecond

		originalCommandRunner := commandRunner
		defer func() { commandRunner = originalCommandRunner }()

		var sendKeysCalls int
		var mu sync.Mutex
		commandRunner = func(name string, args ...string) ([]byte, error) {
			cmdStr := strings.Join(append([]string{name}, args...), " ")
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "repo-101") {
				sendKeysCalls++
				if sendKeysCalls <= 2 {
					return []byte("transient send-keys ssh error"), errors.New("transient send-keys ssh error")
				}
				return []byte("ok"), nil
			}
			return []byte("ok"), nil
		}

		notifyPeerContainers(context.Background(), "owner/repo", []string{"repo-101"}, map[string]bool{"repo-101": true}, 99)

		mu.Lock()
		defer mu.Unlock()
		if sendKeysCalls != 3 {
			t.Errorf("expected tmux send-keys to be called 3 times before succeeding, got %d", sendKeysCalls)
		}
	})

	t.Run("continues to next active peer after exhausting retries", func(t *testing.T) {
		defer restoreRetryDefaults()()
		peerNotifyMaxAttempts = 4
		peerNotifyInitialBackoff = 1 * time.Millisecond
		peerNotifyMaxBackoff = 5 * time.Millisecond

		originalCommandRunner := commandRunner
		defer func() { commandRunner = originalCommandRunner }()

		var repo101Attempts int
		var repo102Sent bool
		var mu sync.Mutex
		commandRunner = func(name string, args ...string) ([]byte, error) {
			cmdStr := strings.Join(append([]string{name}, args...), " ")
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(cmdStr, "repo-101") && strings.Contains(cmdStr, "tmux has-session -t 'repo-101'") {
				repo101Attempts++
			}
			if strings.Contains(cmdStr, "repo-101") && strings.Contains(cmdStr, "tmux has-session") {
				return []byte("persistent ssh error"), errors.New("persistent ssh error")
			}
			if strings.Contains(cmdStr, "repo-102") && strings.Contains(cmdStr, "tmux send-keys") && strings.Contains(cmdStr, "Issue #99 has been updated, please refresh") {
				repo102Sent = true
			}
			return []byte("ok"), nil
		}

		peers := []string{"repo-101", "repo-102"}
		running := map[string]bool{
			"repo-101": true,
			"repo-102": true,
		}
		notifyPeerContainers(context.Background(), "owner/repo", peers, running, 99)

		mu.Lock()
		defer mu.Unlock()
		if repo101Attempts != peerNotifyMaxAttempts {
			t.Errorf("expected repo-101 to be retried %d times, got %d", peerNotifyMaxAttempts, repo101Attempts)
		}
		if !repo102Sent {
			t.Errorf("expected repo-102 to still be notified after repo-101 exhausted retries")
		}
	})

	t.Run("respects context cancellation during backoff", func(t *testing.T) {
		defer restoreRetryDefaults()()
		peerNotifyMaxAttempts = 4
		peerNotifyInitialBackoff = 5 * time.Second
		peerNotifyMaxBackoff = 5 * time.Second

		originalCommandRunner := commandRunner
		defer func() { commandRunner = originalCommandRunner }()

		ctx, cancel := context.WithCancel(context.Background())
		var repo102Called bool
		var mu sync.Mutex
		commandRunner = func(name string, args ...string) ([]byte, error) {
			cmdStr := strings.Join(append([]string{name}, args...), " ")
			if strings.Contains(cmdStr, "repo-101") {
				cancel()
				return []byte("ssh error"), errors.New("ssh error")
			}
			if strings.Contains(cmdStr, "repo-102") {
				mu.Lock()
				repo102Called = true
				mu.Unlock()
			}
			return []byte("ok"), nil
		}

		start := time.Now()
		notifyPeerContainers(ctx, "owner/repo", []string{"repo-101", "repo-102"}, map[string]bool{"repo-101": true, "repo-102": true}, 99)
		elapsed := time.Since(start)

		if elapsed >= 500*time.Millisecond {
			t.Errorf("expected notifyPeerContainers to abort promptly on context cancellation, took %v", elapsed)
		}
		mu.Lock()
		defer mu.Unlock()
		if repo102Called {
			t.Errorf("expected repo-102 NOT to be notified after context cancellation")
		}
	})
}

func TestParseFlags_EurorackDefaultsAndEnvFallbacks(t *testing.T) {
	t.Run("defaults when env unset", func(t *testing.T) {
		t.Setenv("HASS_URL", "")
		t.Setenv("HASS_TOKEN", "")
		t.Setenv("EURORACK_SWITCH_ENTITY", "")
		t.Setenv("EURORACK_MIDI_DEVICE", "")
		t.Setenv("EURORACK_AUDIO_DEVICE", "")

		cfg, err := parseFlags([]string{})
		if err != nil {
			t.Fatalf("unexpected error parsing flags: %v", err)
		}
		if cfg.hassURL != "" {
			t.Errorf("expected hassURL empty, got %q", cfg.hassURL)
		}
		if cfg.hassToken != "" {
			t.Errorf("expected hassToken empty, got %q", cfg.hassToken)
		}
		if cfg.eurorackSwitchEntity != "" {
			t.Errorf("expected eurorackSwitchEntity empty, got %q", cfg.eurorackSwitchEntity)
		}
		if cfg.eurorackMIDIDevice != "" {
			t.Errorf("expected eurorackMIDIDevice empty, got %q", cfg.eurorackMIDIDevice)
		}
		if cfg.eurorackAudioDevice != "" {
			t.Errorf("expected eurorackAudioDevice empty, got %q", cfg.eurorackAudioDevice)
		}
		if cfg.eurorackMIDITimeout != 60*time.Second {
			t.Errorf("expected eurorackMIDITimeout 60s, got %v", cfg.eurorackMIDITimeout)
		}
	})

	t.Run("env fallbacks populate config", func(t *testing.T) {
		t.Setenv("HASS_URL", "http://hass.local:8123")
		t.Setenv("HASS_TOKEN", "env-secret-token")
		t.Setenv("EURORACK_SWITCH_ENTITY", "switch.eurorack_env")
		t.Setenv("EURORACK_MIDI_DEVICE", "MIDI Thing")
		t.Setenv("EURORACK_AUDIO_DEVICE", "Focusrite")

		cfg, err := parseFlags([]string{})
		if err != nil {
			t.Fatalf("unexpected error parsing flags: %v", err)
		}
		if cfg.hassURL != "http://hass.local:8123" {
			t.Errorf("expected hassURL from env, got %q", cfg.hassURL)
		}
		if cfg.hassToken != "env-secret-token" {
			t.Errorf("expected hassToken from env, got %q", cfg.hassToken)
		}
		if cfg.eurorackSwitchEntity != "switch.eurorack_env" {
			t.Errorf("expected eurorackSwitchEntity from env, got %q", cfg.eurorackSwitchEntity)
		}
		if cfg.eurorackMIDIDevice != "MIDI Thing" {
			t.Errorf("expected eurorackMIDIDevice from env, got %q", cfg.eurorackMIDIDevice)
		}
		if cfg.eurorackAudioDevice != "Focusrite" {
			t.Errorf("expected eurorackAudioDevice from env, got %q", cfg.eurorackAudioDevice)
		}
		if cfg.eurorackMIDITimeout != 60*time.Second {
			t.Errorf("expected default eurorackMIDITimeout 60s, got %v", cfg.eurorackMIDITimeout)
		}
	})

	t.Run("explicit flags override env", func(t *testing.T) {
		t.Setenv("HASS_URL", "http://env.local:8123")
		t.Setenv("HASS_TOKEN", "env-token")
		t.Setenv("EURORACK_SWITCH_ENTITY", "switch.env")
		t.Setenv("EURORACK_MIDI_DEVICE", "env-midi")
		t.Setenv("EURORACK_AUDIO_DEVICE", "env-audio")

		cfg, err := parseFlags([]string{
			"-hass_url", "http://flag.local:8123",
			"-hass_token", "flag-token",
			"-eurorack_switch_entity", "switch.flag",
			"-eurorack_midi_device", "flag-midi",
			"-eurorack_audio_device", "flag-audio",
			"-eurorack_midi_timeout", "45s",
		})
		if err != nil {
			t.Fatalf("unexpected error parsing flags: %v", err)
		}
		if cfg.hassURL != "http://flag.local:8123" {
			t.Errorf("expected hassURL from flag, got %q", cfg.hassURL)
		}
		if cfg.hassToken != "flag-token" {
			t.Errorf("expected hassToken from flag, got %q", cfg.hassToken)
		}
		if cfg.eurorackSwitchEntity != "switch.flag" {
			t.Errorf("expected eurorackSwitchEntity from flag, got %q", cfg.eurorackSwitchEntity)
		}
		if cfg.eurorackMIDIDevice != "flag-midi" {
			t.Errorf("expected eurorackMIDIDevice from flag, got %q", cfg.eurorackMIDIDevice)
		}
		if cfg.eurorackAudioDevice != "flag-audio" {
			t.Errorf("expected eurorackAudioDevice from flag, got %q", cfg.eurorackAudioDevice)
		}
		if cfg.eurorackMIDITimeout != 45*time.Second {
			t.Errorf("expected eurorackMIDITimeout 45s, got %v", cfg.eurorackMIDITimeout)
		}
	})

	t.Run("invalid eurorack_midi_timeout returns error", func(t *testing.T) {
		if _, err := parseFlags([]string{"-eurorack_midi_timeout", "invalid"}); err == nil {
			t.Error("expected error parsing invalid eurorack_midi_timeout, got nil")
		}
	})
}

func TestEurorackLabelAndPromptHelpers(t *testing.T) {
	makeIssue := func(labels ...string) *github.Issue {
		var ghLabels []*github.Label
		for _, l := range labels {
			name := l
			ghLabels = append(ghLabels, &github.Label{Name: &name})
		}
		return &github.Issue{Labels: ghLabels}
	}

	cases := []struct {
		name          string
		issue         *github.Issue
		wantEurorack  bool
		wantSeraphine bool
		checkExact    string
		wantExact     bool
		checkPrefix   string
		wantPrefix    bool
	}{
		{
			name:          "nil issue",
			issue:         nil,
			wantEurorack:  false,
			wantSeraphine: false,
			checkExact:    "container-failed",
			wantExact:     false,
			checkPrefix:   "eurorack-",
			wantPrefix:    false,
		},
		{
			name:          "empty labels",
			issue:         makeIssue(),
			wantEurorack:  false,
			wantSeraphine: false,
			checkExact:    "container-failed",
			wantExact:     false,
			checkPrefix:   "seraphine",
			wantPrefix:    false,
		},
		{
			name:          "eurorack-test only",
			issue:         makeIssue("eurorack-test"),
			wantEurorack:  true,
			wantSeraphine: false,
			checkExact:    "eurorack-test",
			wantExact:     true,
			checkPrefix:   "eurorack-",
			wantPrefix:    true,
		},
		{
			name:          "eurorack without hyphen",
			issue:         makeIssue("eurorack"),
			wantEurorack:  false,
			wantSeraphine: false,
			checkExact:    "eurorack",
			wantExact:     true,
			checkPrefix:   "eurorack-",
			wantPrefix:    false,
		},
		{
			name:          "seraphine exact",
			issue:         makeIssue("seraphine"),
			wantEurorack:  false,
			wantSeraphine: true,
			checkExact:    "seraphine",
			wantExact:     true,
			checkPrefix:   "seraphine",
			wantPrefix:    true,
		},
		{
			name:          "seraphine-ready-to-implement",
			issue:         makeIssue("seraphine-ready-to-implement"),
			wantEurorack:  false,
			wantSeraphine: true,
			checkExact:    "seraphine",
			wantExact:     false,
			checkPrefix:   "seraphine",
			wantPrefix:    true,
		},
		{
			name:          "both eurorack-morph and seraphine-ready-to-implement",
			issue:         makeIssue("eurorack-morph", "seraphine-ready-to-implement"),
			wantEurorack:  true,
			wantSeraphine: true,
			checkExact:    "eurorack-morph",
			wantExact:     true,
			checkPrefix:   "eurorack-",
			wantPrefix:    true,
		},
		{
			name:          "hasLabel exact match rejects suffix",
			issue:         makeIssue("container-failed-extra"),
			wantEurorack:  false,
			wantSeraphine: false,
			checkExact:    "container-failed",
			wantExact:     false,
			checkPrefix:   "container-failed",
			wantPrefix:    true,
		},
		{
			name:          "hasLabel exact match accepts container-failed",
			issue:         makeIssue("container-failed"),
			wantEurorack:  false,
			wantSeraphine: false,
			checkExact:    "container-failed",
			wantExact:     true,
			checkPrefix:   "container-",
			wantPrefix:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isEurorackIssue(tc.issue); got != tc.wantEurorack {
				t.Errorf("isEurorackIssue = %v, want %v", got, tc.wantEurorack)
			}
			if got := isSeraphineIssue(tc.issue); got != tc.wantSeraphine {
				t.Errorf("isSeraphineIssue = %v, want %v", got, tc.wantSeraphine)
			}
			if got := hasLabel(tc.issue, tc.checkExact); got != tc.wantExact {
				t.Errorf("hasLabel(%q) = %v, want %v", tc.checkExact, got, tc.wantExact)
			}
			if got := hasLabelPrefix(tc.issue, tc.checkPrefix); got != tc.wantPrefix {
				t.Errorf("hasLabelPrefix(%q) = %v, want %v", tc.checkPrefix, got, tc.wantPrefix)
			}
		})
	}

	wantPrompt := agyInteractivePrefix + ` "Take a look at the status of issue #42 - if the label matches any of the workflows in the brotherlogic/eurorack project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"`
	if got := eurorackStartupCommand(42); got != wantPrompt {
		t.Errorf("eurorackStartupCommand(42) =\n%q\nwant\n%q", got, wantPrompt)
	}
}

func TestRunDevpodCommandWithEnv_HookAndSerialization(t *testing.T) {
	origRunner := commandRunner
	origRunnerWithEnv := commandRunnerWithEnv
	defer func() {
		commandRunner = origRunner
		commandRunnerWithEnv = origRunnerWithEnv
	}()

	var capturedEnv []string
	var capturedName string
	var capturedArgs []string
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		capturedEnv = append([]string(nil), extraEnv...)
		capturedName = name
		capturedArgs = append([]string(nil), args...)
		return []byte("env-ok"), nil
	}

	out, err := runDevpodCommandWithEnv([]string{"PATH=/tmp/wrap:/usr/bin", "FOO=bar"}, devpodExe, "up", "repo")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if string(out) != "env-ok" {
		t.Errorf("expected output 'env-ok', got %q", string(out))
	}
	if capturedName != devpodExe {
		t.Errorf("expected name %q, got %q", devpodExe, capturedName)
	}
	if len(capturedArgs) != 2 || capturedArgs[0] != "up" || capturedArgs[1] != "repo" {
		t.Errorf("unexpected args: %v", capturedArgs)
	}
	if len(capturedEnv) != 2 || capturedEnv[0] != "PATH=/tmp/wrap:/usr/bin" || capturedEnv[1] != "FOO=bar" {
		t.Errorf("unexpected extraEnv: %v", capturedEnv)
	}

	var activeInvocations int32
	var maxActiveInvocations int32
	recordActive := func(name string) func() {
		if !isDevpodCommand(name) {
			return func() {}
		}
		current := atomic.AddInt32(&activeInvocations, 1)
		for {
			max := atomic.LoadInt32(&maxActiveInvocations)
			if current <= max || atomic.CompareAndSwapInt32(&maxActiveInvocations, max, current) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		return func() { atomic.AddInt32(&activeInvocations, -1) }
	}

	commandRunner = func(name string, args ...string) ([]byte, error) {
		done := recordActive(name)
		defer done()
		return []byte("ok"), nil
	}
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		done := recordActive(name)
		defer done()
		return []byte("ok"), nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				_, _ = runDevpodCommandWithEnv([]string{"PATH=/tmp/wrap"}, devpodExe, "up", fmt.Sprintf("id-%d", id))
			} else {
				_, _ = runDevpodCommand(devpodExe, "list")
			}
		}(i)
	}
	wg.Wait()

	if maxActiveInvocations != 1 {
		t.Errorf("expected max active devpod invocations to be 1 (serialized), got %d", maxActiveInvocations)
	}
}

func TestDefaultCommandRunnerWithEnv_PreservesGlobalPath(t *testing.T) {
	origPath := os.Getenv("PATH")
	extraEnv := []string{
		"PATH=/custom/eurorack/wrapper:" + origPath,
		"EURORACK_TEST_VAR=hello",
	}

	out, err := defaultCommandRunnerWithEnv(extraEnv, "sh", "-c", `printf "%s|%s" "$PATH" "$EURORACK_TEST_VAR"`)
	if err != nil {
		t.Fatalf("unexpected error running sh: %v (output: %s)", err, string(out))
	}
	got := string(out)
	if !strings.HasPrefix(got, "/custom/eurorack/wrapper:") {
		t.Errorf("expected subprocess PATH to start with '/custom/eurorack/wrapper:', got %q", got)
	}
	if !strings.HasSuffix(got, "|hello") {
		t.Errorf("expected subprocess output to end with '|hello', got %q", got)
	}
	if afterPath := os.Getenv("PATH"); afterPath != origPath {
		t.Errorf("expected global PATH to remain %q, got %q", origPath, afterPath)
	}
}

func TestListAllOpenIssuesProvider_GHAndFallback(t *testing.T) {
	t.Run("gh called without assignee search and parses unassigned issue", func(t *testing.T) {
		origRunner := commandRunner
		defer func() { commandRunner = origRunner }()

		var capturedName string
		var capturedArgs []string
		commandRunner = func(name string, args ...string) ([]byte, error) {
			capturedName = name
			capturedArgs = append([]string(nil), args...)
			return []byte(`[
				{
					"number": 501,
					"title": "Eurorack Power-On Failed",
					"body": "unassigned failure body",
					"labels": [{"name": "seraphine-bug"}],
					"assignees": []
				}
			]`), nil
		}

		issues, err := listAllOpenIssuesProvider(context.Background(), nil, "brotherlogic", "eurorack")
		if err != nil {
			t.Fatalf("listAllOpenIssuesProvider failed: %v", err)
		}
		if capturedName != "gh" {
			t.Fatalf("expected command 'gh', got %q", capturedName)
		}
		expectedArgs := []string{"issue", "list", "-R", "brotherlogic/eurorack", "--state", "open", "--limit", "300", "--json", "number,title,labels,assignees,body"}
		if len(capturedArgs) != len(expectedArgs) {
			t.Fatalf("expected args %v, got %v", expectedArgs, capturedArgs)
		}
		for i, want := range expectedArgs {
			if capturedArgs[i] != want {
				t.Errorf("arg %d: expected %q, got %q", i, want, capturedArgs[i])
			}
			if capturedArgs[i] == "--search" || capturedArgs[i] == "--assignee" || strings.Contains(capturedArgs[i], "assignee:") {
				t.Errorf("unexpected assignee filter in args: %v", capturedArgs)
			}
		}
		if len(issues) != 1 {
			t.Fatalf("expected 1 issue, got %d", len(issues))
		}
		if issues[0].GetNumber() != 501 {
			t.Errorf("expected issue number 501, got %d", issues[0].GetNumber())
		}
		if issues[0].GetTitle() != "Eurorack Power-On Failed" {
			t.Errorf("expected title 'Eurorack Power-On Failed', got %q", issues[0].GetTitle())
		}
		if issues[0].GetBody() != "unassigned failure body" {
			t.Errorf("expected body 'unassigned failure body', got %q", issues[0].GetBody())
		}
		if len(issues[0].Labels) != 1 || issues[0].Labels[0].GetName() != "seraphine-bug" {
			t.Errorf("expected label 'seraphine-bug', got %+v", issues[0].Labels)
		}
		if len(issues[0].Assignees) != 0 {
			t.Errorf("expected unassigned issue, got assignees %+v", issues[0].Assignees)
		}
	})

	t.Run("API fallback omits assignee filter", func(t *testing.T) {
		origRunner := commandRunner
		defer func() { commandRunner = origRunner }()
		commandRunner = func(name string, args ...string) ([]byte, error) {
			return nil, fmt.Errorf("gh failed")
		}

		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		defer srv.Close()

		client := github.NewClient(nil)
		u, _ := url.Parse(srv.URL + "/")
		client.BaseURL = u
		client.UploadURL = u

		var capturedState, capturedAssignee, capturedPerPage string
		mux.HandleFunc("/repos/brotherlogic/eurorack/issues", func(w http.ResponseWriter, r *http.Request) {
			capturedState = r.URL.Query().Get("state")
			capturedAssignee = r.URL.Query().Get("assignee")
			capturedPerPage = r.URL.Query().Get("per_page")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `[{"number": 502, "title": "Unassigned API Issue", "body": "details"}]`)
		})

		issues, err := listAllOpenIssuesProvider(context.Background(), client, "brotherlogic", "eurorack")
		if err != nil {
			t.Fatalf("expected no error from fallback, got %v", err)
		}
		if capturedState != "open" {
			t.Errorf("expected state 'open', got %q", capturedState)
		}
		if capturedAssignee != "" {
			t.Errorf("expected empty assignee query param, got %q", capturedAssignee)
		}
		if capturedPerPage != "100" {
			t.Errorf("expected per_page '100', got %q", capturedPerPage)
		}
		if len(issues) != 1 || issues[0].GetNumber() != 502 {
			t.Fatalf("expected issue 502, got %+v", issues)
		}
	})

	t.Run("gh failure with nil client returns error", func(t *testing.T) {
		origRunner := commandRunner
		defer func() { commandRunner = origRunner }()
		commandRunner = func(name string, args ...string) ([]byte, error) {
			return nil, fmt.Errorf("gh unavailable")
		}

		if _, err := listAllOpenIssuesProvider(context.Background(), nil, "brotherlogic", "eurorack"); err == nil {
			t.Fatal("expected error when gh fails and client is nil")
		}
	})
}

func TestReportEurorackFailure_PowerOn_CreateAndDeduplicateUnassigned(t *testing.T) {
	origListAll := listAllOpenIssuesProvider
	origListOpen := listOpenIssuesProvider
	defer func() {
		listAllOpenIssuesProvider = origListAll
		listOpenIssuesProvider = origListOpen
	}()

	listOpenIssuesProvider = func(ctx context.Context, client *github.Client, owner, repoName string) ([]*github.Issue, error) {
		t.Errorf("expected listOpenIssuesProvider NOT to be called, got %s/%s", owner, repoName)
		return nil, fmt.Errorf("should not be called")
	}

	var mu sync.Mutex
	var openIssues []map[string]interface{}
	var created []*github.IssueRequest

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/repos/brotherlogic/eurorack/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(openIssues)
			return
		}
		if r.Method == http.MethodPost {
			var req github.IssueRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("failed to decode issue request: %v", err)
			}
			created = append(created, &req)
			openIssues = append(openIssues, map[string]interface{}{
				"number":    len(created),
				"title":     req.GetTitle(),
				"body":      req.GetBody(),
				"assignees": []interface{}{},
			})
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"number": %d}`, len(created))
			return
		}
	})

	client := github.NewClient(nil)
	u, _ := url.Parse(srv.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	listAllOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repoName string) ([]*github.Issue, error) {
		issues, _, err := cl.Issues.ListByRepo(ctx, owner, repoName, &github.IssueListByRepoOptions{State: "open"})
		return issues, err
	}

	// 1. First power-on failure creates an issue in brotherlogic/eurorack.
	reportEurorackFailure(context.Background(), client, "Eurorack Power-On Failed", "brotherlogic", "synth", 77, errors.New("HA 503"), "MIDI wait skipped")

	mu.Lock()
	if len(created) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 created issue, got %d", len(created))
	}
	first := created[0]
	mu.Unlock()

	if first.GetTitle() != "Eurorack Power-On Failed" {
		t.Errorf("expected title 'Eurorack Power-On Failed', got %q", first.GetTitle())
	}
	if first.Labels == nil || len(*first.Labels) != 1 || (*first.Labels)[0] != "seraphine-bug" {
		t.Errorf("expected labels ['seraphine-bug'], got %v", first.Labels)
	}
	body := first.GetBody()
	for _, want := range []string{"brotherlogic/synth#77", "Power-On / USB MIDI Readiness", "HA 503", "MIDI wait skipped"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q, got:\n%s", want, body)
		}
	}

	// 2. Second failure for the same triggering issue deduplicates against the unassigned open issue.
	reportEurorackFailure(context.Background(), client, "Eurorack Power-On Failed", "brotherlogic", "synth", 77, errors.New("HA 503 retry"), "still failing")
	mu.Lock()
	if len(created) != 1 {
		mu.Unlock()
		t.Fatalf("expected duplicate power-on failure to be skipped, got %d created issues", len(created))
	}
	mu.Unlock()

	// 3. Failure for a different triggering issue creates a new issue.
	reportEurorackFailure(context.Background(), client, "Eurorack Power-On Failed", "brotherlogic", "synth", 88, errors.New("MIDI timeout"), "no output port")
	mu.Lock()
	if len(created) != 2 {
		mu.Unlock()
		t.Fatalf("expected 2 created issues for distinct triggering issue #88, got %d", len(created))
	}
	if !strings.Contains(created[1].GetBody(), "brotherlogic/synth#88") {
		mu.Unlock()
		t.Errorf("expected second issue body to contain 'brotherlogic/synth#88', got:\n%s", created[1].GetBody())
	} else {
		mu.Unlock()
	}

	// 4. Failure for #7 must NOT falsely deduplicate against existing #77 issue.
	reportEurorackFailure(context.Background(), client, "Eurorack Power-On Failed", "brotherlogic", "synth", 7, errors.New("HA 500"), "distinct issue 7")
	mu.Lock()
	defer mu.Unlock()
	if len(created) != 3 {
		t.Fatalf("expected 3 created issues for distinct triggering issue #7, got %d", len(created))
	}
	if !strings.Contains(created[2].GetBody(), "brotherlogic/synth#7") {
		t.Errorf("expected third issue body to contain 'brotherlogic/synth#7', got:\n%s", created[2].GetBody())
	}
}

func TestContainsTriggerRef(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		triggerRef string
		want       bool
	}{
		{
			name:       "empty trigger ref matches",
			body:       "anything",
			triggerRef: "",
			want:       true,
		},
		{
			name:       "exact owner/repo#num match",
			body:       "* **Triggering Issue:** brotherlogic/synth#7\n",
			triggerRef: "brotherlogic/synth#7",
			want:       true,
		},
		{
			name:       "prefix issue number does not match longer number",
			body:       "* **Triggering Issue:** brotherlogic/synth#77\n",
			triggerRef: "brotherlogic/synth#7",
			want:       false,
		},
		{
			name:       "different owner suffix does not match",
			body:       "* **Triggering Issue:** other-brotherlogic/synth#7\n",
			triggerRef: "brotherlogic/synth#7",
			want:       false,
		},
		{
			name:       "short #num matches full owner/repo#num",
			body:       "* **Triggering Issue:** brotherlogic/synth#7\n",
			triggerRef: "#7",
			want:       true,
		},
		{
			name:       "short #num does not match longer number",
			body:       "* **Triggering Issue:** brotherlogic/synth#77\n",
			triggerRef: "#7",
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := containsTriggerRef(tc.body, tc.triggerRef); got != tc.want {
				t.Errorf("containsTriggerRef(%q, %q) = %v, want %v", tc.body, tc.triggerRef, got, tc.want)
			}
		})
	}
}

func TestReportEurorackFailure_PowerOff_CreateAndDeduplicate(t *testing.T) {
	origListAll := listAllOpenIssuesProvider
	defer func() { listAllOpenIssuesProvider = origListAll }()

	var mu sync.Mutex
	var openIssues []map[string]interface{}
	var created []*github.IssueRequest

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/repos/brotherlogic/eurorack/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(openIssues)
			return
		}
		if r.Method == http.MethodPost {
			var req github.IssueRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("failed to decode issue request: %v", err)
			}
			created = append(created, &req)
			openIssues = append(openIssues, map[string]interface{}{
				"number":    len(created),
				"title":     req.GetTitle(),
				"body":      req.GetBody(),
				"assignees": []interface{}{},
			})
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"number": %d}`, len(created))
			return
		}
	})

	client := github.NewClient(nil)
	u, _ := url.Parse(srv.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	listAllOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repoName string) ([]*github.Issue, error) {
		issues, _, err := cl.Issues.ListByRepo(ctx, owner, repoName, &github.IssueListByRepoOptions{State: "open"})
		return issues, err
	}

	reportEurorackFailure(context.Background(), client, "Eurorack Power-Off Failed", "brotherlogic", "synth", 77, errors.New("HA timeout"), "switch.eurorack failed")

	mu.Lock()
	if len(created) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 created issue, got %d", len(created))
	}
	first := created[0]
	mu.Unlock()

	if first.GetTitle() != "Eurorack Power-Off Failed" {
		t.Errorf("expected title 'Eurorack Power-Off Failed', got %q", first.GetTitle())
	}
	if first.Labels == nil || len(*first.Labels) != 1 || (*first.Labels)[0] != "seraphine-bug" {
		t.Errorf("expected labels ['seraphine-bug'], got %v", first.Labels)
	}
	body := first.GetBody()
	for _, want := range []string{"synth-77", "brotherlogic/synth#77", "HA timeout", "switch.eurorack failed"} {
		if !strings.Contains(body, want) {
			t.Errorf("expected body to contain %q, got:\n%s", want, body)
		}
	}
	if !strings.Contains(strings.ToLower(body), "still be powered on") {
		t.Errorf("expected body to warn that the rack may still be powered on, got:\n%s", body)
	}

	// Second call for a different triggering issue number deduplicates by title alone.
	reportEurorackFailure(context.Background(), client, "Eurorack Power-Off Failed", "brotherlogic", "synth", 99, errors.New("HA timeout again"), "switch.eurorack still failing")
	mu.Lock()
	defer mu.Unlock()
	if len(created) != 1 {
		t.Fatalf("expected power-off failure to deduplicate by title, got %d created issues", len(created))
	}
}

func TestReportEurorackFailure_FallbackOn403And404(t *testing.T) {
	// nil client should return safely without panicking.
	reportEurorackFailure(context.Background(), nil, "Eurorack Power-On Failed", "brotherlogic", "synth", 1, errors.New("err"), "details")

	for _, statusCode := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("HTTP_%d", statusCode), func(t *testing.T) {
			origListAll := listAllOpenIssuesProvider
			defer func() { listAllOpenIssuesProvider = origListAll }()

			var mu sync.Mutex
			var primaryListCalled, primaryCreateCalled bool
			var fallbackListCalled, fallbackCreateCalled bool
			var fallbackOpenIssues []map[string]interface{}
			var fallbackCreated []*github.IssueRequest

			mux := http.NewServeMux()
			srv := httptest.NewServer(mux)
			defer srv.Close()

			mux.HandleFunc("/repos/brotherlogic/eurorack/issues", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodPost {
					primaryCreateCalled = true
					w.WriteHeader(statusCode)
					fmt.Fprintf(w, `{"message": "error %d"}`, statusCode)
					return
				}
				primaryListCalled = true
				fmt.Fprint(w, `[]`)
			})

			mux.HandleFunc("/repos/brotherlogic/devcontainer-manager/issues", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodPost {
					fallbackCreateCalled = true
					var req github.IssueRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					fallbackCreated = append(fallbackCreated, &req)
					fallbackOpenIssues = append(fallbackOpenIssues, map[string]interface{}{
						"number":    len(fallbackCreated),
						"title":     req.GetTitle(),
						"body":      req.GetBody(),
						"assignees": []interface{}{},
					})
					w.WriteHeader(http.StatusCreated)
					fmt.Fprintf(w, `{"number": %d}`, len(fallbackCreated))
					return
				}
				fallbackListCalled = true
				_ = json.NewEncoder(w).Encode(fallbackOpenIssues)
			})

			client := github.NewClient(nil)
			u, _ := url.Parse(srv.URL + "/")
			client.BaseURL = u
			client.UploadURL = u

			listAllOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repoName string) ([]*github.Issue, error) {
				issues, _, err := cl.Issues.ListByRepo(ctx, owner, repoName, &github.IssueListByRepoOptions{State: "open"})
				return issues, err
			}

			reportEurorackFailure(context.Background(), client, "Eurorack Power-On Failed", "brotherlogic", "synth", 55, errors.New("HA error"), "details")

			mu.Lock()
			if !primaryListCalled || !primaryCreateCalled {
				mu.Unlock()
				t.Errorf("expected primary repo list (%v) and create (%v) to be called", primaryListCalled, primaryCreateCalled)
			} else if !fallbackListCalled || !fallbackCreateCalled {
				mu.Unlock()
				t.Errorf("expected fallback repo list (%v) and create (%v) to be called", fallbackListCalled, fallbackCreateCalled)
			} else if len(fallbackCreated) != 1 {
				mu.Unlock()
				t.Fatalf("expected 1 fallback issue created, got %d", len(fallbackCreated))
			} else {
				req := fallbackCreated[0]
				mu.Unlock()
				if req.Labels == nil || len(*req.Labels) != 1 || (*req.Labels)[0] != "seraphine-bug" {
					t.Errorf("expected fallback label ['seraphine-bug'], got %v", req.Labels)
				}
			}

			// Second call should deduplicate against the unassigned fallback issue.
			reportEurorackFailure(context.Background(), client, "Eurorack Power-On Failed", "brotherlogic", "synth", 55, errors.New("HA error"), "details")
			mu.Lock()
			defer mu.Unlock()
			if len(fallbackCreated) != 1 {
				t.Errorf("expected fallback deduplication to keep 1 created issue, got %d", len(fallbackCreated))
			}
		})
	}
}

func TestSortReposByLastUpdated_SortsAndCachesWithinTTL(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	origNow := repoSortNow
	origTTL := repoPushedAtCacheTTL
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		repoSortNow = origNow
		repoPushedAtCacheTTL = origTTL
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	currentNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repoSortNow = func() time.Time { return currentNow }
	repoPushedAtCacheTTL = 3 * time.Hour

	timestamps := map[string]time.Time{
		"owner/oldest": time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		"owner/newest": time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC),
		"owner/middle": time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
	}

	var fetchCount int32
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		atomic.AddInt32(&fetchCount, 1)
		return timestamps[repo], nil
	}

	repos := []string{"owner/oldest", "owner/middle", "owner/newest"}
	sortReposByLastUpdated(repos)

	if got := atomic.LoadInt32(&fetchCount); got != 3 {
		t.Fatalf("expected 3 initial fetches, got %d", got)
	}
	wantOrder := []string{"owner/newest", "owner/middle", "owner/oldest"}
	for i, want := range wantOrder {
		if repos[i] != want {
			t.Errorf("initial sort index %d: expected %s, got %s", i, want, repos[i])
		}
	}

	// Subsequent call 5 minutes later (within 3h TTL) should make 0 additional fetches.
	currentNow = currentNow.Add(5 * time.Minute)
	reposSecond := []string{"owner/oldest", "owner/middle", "owner/newest"}
	sortReposByLastUpdated(reposSecond)

	if got := atomic.LoadInt32(&fetchCount); got != 3 {
		t.Fatalf("expected 0 additional fetches within TTL (still 3 total), got %d", got)
	}
	for i, want := range wantOrder {
		if reposSecond[i] != want {
			t.Errorf("cached sort index %d: expected %s, got %s", i, want, reposSecond[i])
		}
	}
}

func TestSortReposByLastUpdated_RefreshesAfterTTLExpiry(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	origNow := repoSortNow
	origTTL := repoPushedAtCacheTTL
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		repoSortNow = origNow
		repoPushedAtCacheTTL = origTTL
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	currentNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repoSortNow = func() time.Time { return currentNow }
	repoPushedAtCacheTTL = 3 * time.Hour

	var mu sync.Mutex
	timestamps := map[string]time.Time{
		"owner/repo-a": time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		"owner/repo-b": time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
	}
	var fetchCount int32
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		atomic.AddInt32(&fetchCount, 1)
		mu.Lock()
		defer mu.Unlock()
		return timestamps[repo], nil
	}

	repos := []string{"owner/repo-b", "owner/repo-a"}
	sortReposByLastUpdated(repos)
	if repos[0] != "owner/repo-a" || repos[1] != "owner/repo-b" {
		t.Fatalf("unexpected initial order: %v", repos)
	}

	// Update repo-b to be newer and advance clock past TTL.
	mu.Lock()
	timestamps["owner/repo-b"] = time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	mu.Unlock()
	currentNow = currentNow.Add(3*time.Hour + time.Minute)

	reposAfter := []string{"owner/repo-a", "owner/repo-b"}
	sortReposByLastUpdated(reposAfter)

	if got := atomic.LoadInt32(&fetchCount); got != 4 {
		t.Fatalf("expected 4 total fetches after TTL expiry, got %d", got)
	}
	if reposAfter[0] != "owner/repo-b" || reposAfter[1] != "owner/repo-a" {
		t.Errorf("expected refreshed order [owner/repo-b, owner/repo-a], got %v", reposAfter)
	}
}

func TestSortReposByLastUpdated_OnlyFetchesUncachedRepos(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	origNow := repoSortNow
	origTTL := repoPushedAtCacheTTL
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		repoSortNow = origNow
		repoPushedAtCacheTTL = origTTL
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	currentNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repoSortNow = func() time.Time { return currentNow }
	repoPushedAtCacheTTL = 3 * time.Hour

	timestamps := map[string]time.Time{
		"owner/repo-a": time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		"owner/repo-b": time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		"owner/repo-c": time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
	}

	var mu sync.Mutex
	var fetched []string
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		mu.Lock()
		fetched = append(fetched, repo)
		mu.Unlock()
		return timestamps[repo], nil
	}

	repos1 := []string{"owner/repo-a", "owner/repo-b"}
	sortReposByLastUpdated(repos1)

	currentNow = currentNow.Add(10 * time.Minute)
	mu.Lock()
	fetched = nil
	mu.Unlock()

	repos2 := []string{"owner/repo-a", "owner/repo-b", "owner/repo-c"}
	sortReposByLastUpdated(repos2)

	mu.Lock()
	defer mu.Unlock()
	if len(fetched) != 1 || fetched[0] != "owner/repo-c" {
		t.Fatalf("expected only [owner/repo-c] to be fetched, got %v", fetched)
	}
	wantOrder := []string{"owner/repo-c", "owner/repo-b", "owner/repo-a"}
	for i, want := range wantOrder {
		if repos2[i] != want {
			t.Errorf("index %d: expected %s, got %s", i, want, repos2[i])
		}
	}
}

func TestSortReposByLastUpdated_FetchFailurePreservesStaleAndThrottlesRetries(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	origNow := repoSortNow
	origTTL := repoPushedAtCacheTTL
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		repoSortNow = origNow
		repoPushedAtCacheTTL = origTTL
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	currentNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repoSortNow = func() time.Time { return currentNow }
	repoPushedAtCacheTTL = 3 * time.Hour

	var mu sync.Mutex
	failRepoA := false
	timestamps := map[string]time.Time{
		"owner/repo-a": time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
		"owner/repo-b": time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC),
	}

	var fetchCount int32
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		atomic.AddInt32(&fetchCount, 1)
		mu.Lock()
		defer mu.Unlock()
		if repo == "owner/repo-a" && failRepoA {
			return time.Time{}, errors.New("rate limit exceeded")
		}
		return timestamps[repo], nil
	}

	repos := []string{"owner/repo-b", "owner/repo-a"}
	sortReposByLastUpdated(repos)
	if repos[0] != "owner/repo-a" {
		t.Fatalf("expected owner/repo-a first initially, got %v", repos)
	}

	// Expire TTL and make repo-a fail on refresh.
	mu.Lock()
	failRepoA = true
	mu.Unlock()
	currentNow = currentNow.Add(4 * time.Hour)

	reposOnFailure := []string{"owner/repo-b", "owner/repo-a"}
	sortReposByLastUpdated(reposOnFailure)
	if got := atomic.LoadInt32(&fetchCount); got != 4 {
		t.Fatalf("expected 4 total fetches after expiry, got %d", got)
	}
	if reposOnFailure[0] != "owner/repo-a" || reposOnFailure[1] != "owner/repo-b" {
		t.Errorf("expected stale timestamp for owner/repo-a to preserve order, got %v", reposOnFailure)
	}

	// Retry 5 minutes later should not re-fetch the failed repo immediately.
	currentNow = currentNow.Add(5 * time.Minute)
	reposRetry := []string{"owner/repo-b", "owner/repo-a"}
	sortReposByLastUpdated(reposRetry)
	if got := atomic.LoadInt32(&fetchCount); got != 4 {
		t.Fatalf("expected 0 additional fetches 5m after failure (still 4 total), got %d", got)
	}
}

func TestSortReposByLastUpdated_SingleOrEmptyRepoSkipsFetch(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	var fetchCount int32
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		atomic.AddInt32(&fetchCount, 1)
		return time.Now(), nil
	}

	sortReposByLastUpdated(nil)
	sortReposByLastUpdated([]string{})
	sortReposByLastUpdated([]string{"owner/only-one"})

	if got := atomic.LoadInt32(&fetchCount); got != 0 {
		t.Errorf("expected 0 fetches for empty/single repo slices, got %d", got)
	}
}

func TestRun_SkipsSortReposFetchWhenAllBaseContainersRunning(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	origGHProvider := gitHubClientProvider
	origCmdRunner := commandRunner
	origConfigDir := getConfigDir
	origGlobalCache := globalCache
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		gitHubClientProvider = origGHProvider
		commandRunner = origCmdRunner
		getConfigDir = origConfigDir
		globalCache = origGlobalCache
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	tmpDir := t.TempDir()
	getConfigDir = func() string { return tmpDir }
	globalCache = srvPkg.NewCache()

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	if _, err := tmpFile.WriteString("owner/repo-a\nowner/repo-b\n"); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}
	tmpFile.Close()

	var fetchCount int32
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		atomic.AddInt32(&fetchCount, 1)
		return time.Now(), nil
	}

	gitHubClientProvider = func() (*github.Client, error) {
		return nil, errors.New("no github client in test")
	}

	var cmdMu sync.Mutex
	commandRunner = func(name string, args ...string) ([]byte, error) {
		cmdMu.Lock()
		defer cmdMu.Unlock()
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "repo-a"}, {"id": "repo-b"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("repo-a|sh.loft.devpod.workspace.id=repo-a\nrepo-b|sh.loft.devpod.workspace.id=repo-b\n"), nil
		}
		return []byte("ok"), nil
	}

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}

	if got := atomic.LoadInt32(&fetchCount); got != 0 {
		t.Errorf("expected 0 pushed_at fetches when all base containers are running, got %d", got)
	}
}

func TestRun_FetchesSortReposOnceWhenBaseContainerUnstarted(t *testing.T) {
	origProvider := fetchRepoPushedAtProvider
	origNow := repoSortNow
	origTTL := repoPushedAtCacheTTL
	origGHProvider := gitHubClientProvider
	origCmdRunner := commandRunner
	origConfigDir := getConfigDir
	origGlobalCache := globalCache
	defer func() {
		fetchRepoPushedAtProvider = origProvider
		repoSortNow = origNow
		repoPushedAtCacheTTL = origTTL
		gitHubClientProvider = origGHProvider
		commandRunner = origCmdRunner
		getConfigDir = origConfigDir
		globalCache = origGlobalCache
		resetRepoPushedAtCache()
	}()
	resetRepoPushedAtCache()

	tmpDir := t.TempDir()
	getConfigDir = func() string { return tmpDir }
	globalCache = srvPkg.NewCache()

	currentNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	repoSortNow = func() time.Time { return currentNow }
	repoPushedAtCacheTTL = 3 * time.Hour

	tmpFile, err := os.CreateTemp("", "container_list_*")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	if _, err := tmpFile.WriteString("owner/repo-a\nowner/repo-b\n"); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}
	tmpFile.Close()

	timestamps := map[string]time.Time{
		"owner/repo-a": time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		"owner/repo-b": time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
	}
	var fetchCount int32
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		atomic.AddInt32(&fetchCount, 1)
		return timestamps[repo], nil
	}

	gitHubClientProvider = func() (*github.Client, error) {
		return nil, errors.New("no github client in test")
	}

	var cmdMu sync.Mutex
	var upOrder []string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		cmdMu.Lock()
		defer cmdMu.Unlock()
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			// Only repo-a is running; repo-b is unstarted.
			return []byte(`[{"id": "repo-a"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("repo-a|sh.loft.devpod.workspace.id=repo-a\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			upOrder = append(upOrder, strings.Join(args, " "))
		}
		return []byte("ok"), nil
	}

	cfg := &config{
		once:               true,
		containerList:      tmpFile.Name(),
		maxIssueContainers: 5,
	}

	// First cycle: repo-b is unstarted -> should fetch pushed_at for both repos (2 calls).
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error on first cycle: %v", err)
	}
	if got := atomic.LoadInt32(&fetchCount); got != 2 {
		t.Fatalf("expected 2 pushed_at fetches on first cycle, got %d", got)
	}
	cmdMu.Lock()
	firstCycleUps := append([]string(nil), upOrder...)
	cmdMu.Unlock()
	if len(firstCycleUps) != 1 || !strings.Contains(firstCycleUps[0], "owner/repo-b") || strings.Contains(firstCycleUps[0], "owner/repo-a") {
		t.Fatalf("expected only owner/repo-b to be started via devpod up, got %v", firstCycleUps)
	}

	// Second cycle 5 minutes later (still unstarted, within TTL) -> 0 additional fetches.
	currentNow = currentNow.Add(5 * time.Minute)
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error on second cycle: %v", err)
	}
	if got := atomic.LoadInt32(&fetchCount); got != 2 {
		t.Errorf("expected 0 additional pushed_at fetches on second cycle within TTL, got %d total", got)
	}
}

type eurorackEventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *eurorackEventRecorder) record(event string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *eurorackEventRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	copy(out, r.events)
	return out
}

type mockEurorackPowerController struct {
	mu           sync.Mutex
	turnOnCalls  int
	turnOffCalls int
	turnOnErr    error
	turnOffErr   error
	recorder     *eurorackEventRecorder
}

func (m *mockEurorackPowerController) TurnOn(ctx context.Context) error {
	m.mu.Lock()
	m.turnOnCalls++
	err := m.turnOnErr
	rec := m.recorder
	m.mu.Unlock()
	if rec != nil {
		rec.record("turn_on")
	}
	return err
}

func (m *mockEurorackPowerController) TurnOff(ctx context.Context) error {
	m.mu.Lock()
	m.turnOffCalls++
	err := m.turnOffErr
	rec := m.recorder
	m.mu.Unlock()
	if rec != nil {
		rec.record("turn_off")
	}
	return err
}

func (m *mockEurorackPowerController) counts() (onCalls, offCalls int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turnOnCalls, m.turnOffCalls
}

type mockEurorackHardwareProbe struct {
	mu          sync.Mutex
	midiCalls   int
	audioCalls  int
	midiDevice  string
	midiErr     error
	audioDevice string
	audioErr    error
	recorder    *eurorackEventRecorder
}

func (m *mockEurorackHardwareProbe) WaitForUSBMIDIOut(ctx context.Context) (string, error) {
	m.mu.Lock()
	m.midiCalls++
	dev, err := m.midiDevice, m.midiErr
	rec := m.recorder
	m.mu.Unlock()
	if rec != nil {
		rec.record("wait_midi")
	}
	return dev, err
}

func (m *mockEurorackHardwareProbe) CheckAudioInput(ctx context.Context) (string, error) {
	m.mu.Lock()
	m.audioCalls++
	dev, err := m.audioDevice, m.audioErr
	rec := m.recorder
	m.mu.Unlock()
	if rec != nil {
		rec.record("check_audio")
	}
	return dev, err
}

func (m *mockEurorackHardwareProbe) counts() (midiCalls, audioCalls int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.midiCalls, m.audioCalls
}

type eurorackTestEnv struct {
	t           *testing.T
	configDir   string
	listFile    string
	wrapperDir  string
	recorder    *eurorackEventRecorder
	power       *mockEurorackPowerController
	probe       *mockEurorackHardwareProbe
	manager     *eurorack.Manager
	mux         *http.ServeMux
	server      *httptest.Server
	client      *github.Client
	mu          sync.Mutex
	cleanupCnt  int
	standardUps []string
	wrappedUps  []string
	wrappedEnvs [][]string
	deletes     []string
	injected    []string
	addedLabels map[string][]string
	rmLabels    map[string][]string
	created          map[string][]*github.IssueRequest
	openIssues       map[string][]*github.Issue
	devcontainerJSON string
	devcontainerSHA  string
}

func newEurorackTestEnv(t *testing.T, repos []string) *eurorackTestEnv {
	t.Helper()

	origConfigDir := getConfigDir
	origCache := globalCache
	origPollingInterval := pollingInterval
	origPollingTimeout := pollingTimeout
	origGHProvider := gitHubClientProvider
	origListProvider := listOpenIssuesProvider
	origListAllProvider := listAllOpenIssuesProvider
	origCmdRunner := commandRunner
	origCmdRunnerWithEnv := commandRunnerWithEnv
	origFetchPushedAt := fetchRepoPushedAtProvider
	origPowerProvider := eurorackPowerControllerProvider
	origProbeProvider := eurorackHardwareProbeProvider
	origMgrProvider := eurorackManagerProvider
	origAudioGIDProvider := eurorackResolveAudioGIDProvider
	origLookPathProvider := eurorackLookPathProvider
	origWrapperProvider := eurorackPrepareWrapperProvider

	configDir := t.TempDir()
	wrapperDir := filepath.Join(t.TempDir(), "docker-wrapper")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatalf("failed to create wrapper dir: %v", err)
	}
	listFile := filepath.Join(t.TempDir(), "container.list")
	if err := os.WriteFile(listFile, []byte(strings.Join(repos, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("failed to write container list: %v", err)
	}

	rec := &eurorackEventRecorder{}
	power := &mockEurorackPowerController{recorder: rec}
	probe := &mockEurorackHardwareProbe{
		midiDevice:  "/dev/snd/midiC1D0 (card 1: MIDI Thing V2)",
		audioDevice: "/dev/snd/pcmC2D0c (card 2: USB Audio)",
		recorder:    rec,
	}
	mgr := eurorack.NewManager(filepath.Join(configDir, "eurorack_state.json"))

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	client := github.NewClient(nil)
	u, _ := url.Parse(srv.URL + "/")
	client.BaseURL = u
	client.UploadURL = u

	env := &eurorackTestEnv{
		t:           t,
		configDir:   configDir,
		listFile:    listFile,
		wrapperDir:  wrapperDir,
		recorder:    rec,
		power:       power,
		probe:       probe,
		manager:     mgr,
		mux:         mux,
		server:      srv,
		client:      client,
		addedLabels: make(map[string][]string),
		rmLabels:    make(map[string][]string),
		created:     make(map[string][]*github.IssueRequest),
		openIssues:  make(map[string][]*github.Issue),
	}

	getConfigDir = func() string { return configDir }
	globalCache = srvPkg.NewCache()
	pollingInterval = 5 * time.Millisecond
	pollingTimeout = 250 * time.Millisecond
	gitHubClientProvider = func() (*github.Client, error) { return client, nil }
	fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
		return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), nil
	}
	eurorackPowerControllerProvider = func(cfg *config) eurorack.PowerController { return power }
	eurorackHardwareProbeProvider = func(cfg *config) eurorack.HardwareProbe { return probe }
	eurorackManagerProvider = func() *eurorack.Manager { return mgr }
	eurorackResolveAudioGIDProvider = func() (string, error) { return "29", nil }
	eurorackLookPathProvider = func(file string) (string, error) { return "/usr/bin/docker", nil }
	eurorackPrepareWrapperProvider = func(realDockerPath, audioGID string) (string, func(), error) {
		if realDockerPath != "/usr/bin/docker" || audioGID != "29" {
			return "", nil, fmt.Errorf("unexpected wrapper args: %q %q", realDockerPath, audioGID)
		}
		return wrapperDir, func() {
			env.mu.Lock()
			env.cleanupCnt++
			env.mu.Unlock()
		}, nil
	}

	listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
		env.mu.Lock()
		defer env.mu.Unlock()
		key := owner + "/" + repo
		var out []*github.Issue
		for _, iss := range env.openIssues[key] {
			if iss.GetState() == "" || iss.GetState() == "open" {
				out = append(out, iss)
			}
		}
		return out, nil
	}
	listAllOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
		env.mu.Lock()
		defer env.mu.Unlock()
		key := owner + "/" + repo
		var out []*github.Issue
		for _, iss := range env.openIssues[key] {
			if iss.GetState() == "" || iss.GetState() == "open" {
				out = append(out, iss)
			}
		}
		return out, nil
	}

	t.Cleanup(func() {
		srv.Close()
		getConfigDir = origConfigDir
		globalCache = origCache
		pollingInterval = origPollingInterval
		pollingTimeout = origPollingTimeout
		gitHubClientProvider = origGHProvider
		listOpenIssuesProvider = origListProvider
		listAllOpenIssuesProvider = origListAllProvider
		commandRunner = origCmdRunner
		commandRunnerWithEnv = origCmdRunnerWithEnv
		fetchRepoPushedAtProvider = origFetchPushedAt
		eurorackPowerControllerProvider = origPowerProvider
		eurorackHardwareProbeProvider = origProbeProvider
		eurorackManagerProvider = origMgrProvider
		eurorackResolveAudioGIDProvider = origAudioGIDProvider
		eurorackLookPathProvider = origLookPathProvider
		eurorackPrepareWrapperProvider = origWrapperProvider
		resetRepoPushedAtCache()
	})

	return env
}

func makeTestIssue(num int, title string, labels []string, assigned bool) *github.Issue {
	var ghLabels []*github.Label
	for _, l := range labels {
		name := l
		ghLabels = append(ghLabels, &github.Label{Name: &name})
	}
	var assignee *github.User
	var assignees []*github.User
	if assigned {
		login := "brotherlogic-automation"
		assignee = &github.User{Login: &login}
		assignees = []*github.User{assignee}
	}
	state := "open"
	return &github.Issue{
		Number:    &num,
		Title:     &title,
		State:     &state,
		Labels:    ghLabels,
		Assignee:  assignee,
		Assignees: assignees,
	}
}

func (e *eurorackTestEnv) registerRepoGitHubHandlers(owner, repo string) {
	e.mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/git/ref/", owner, repo), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ref":"refs/heads/feature/test","object":{"sha":"deadbeef"}}`)
	})
	e.mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/contents/.devcontainer/devcontainer.json", owner, repo), func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		body := e.devcontainerJSON
		sha := e.devcontainerSHA
		e.mu.Unlock()
		if body == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		encoded := base64.StdEncoding.EncodeToString([]byte(body))
		fmt.Fprintf(w, `{"type":"file","encoding":"base64","sha":"%s","content":"%s"}`, sha, encoded)
	})
	e.mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/contents/devcontainer.json", owner, repo), func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	e.mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/issues", owner, repo), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			var req github.IssueRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			key := owner + "/" + repo
			e.mu.Lock()
			e.created[key] = append(e.created[key], &req)
			num := 900 + len(e.created[key])
			title := req.GetTitle()
			body := req.GetBody()
			var lbls []*github.Label
			if req.Labels != nil {
				for _, l := range *req.Labels {
					ln := l
					lbls = append(lbls, &github.Label{Name: &ln})
				}
			}
			st := "open"
			e.openIssues[key] = append(e.openIssues[key], &github.Issue{
				Number: &num,
				Title:  &title,
				Body:   &body,
				State:  &st,
				Labels: lbls,
			})
			e.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(&github.Issue{Number: &num, Title: &title, Body: &body})
			return
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `[]`)
	})
	e.mux.HandleFunc(fmt.Sprintf("/repos/%s/%s/issues/", owner, repo), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		rest := strings.TrimPrefix(r.URL.Path, fmt.Sprintf("/repos/%s/%s/issues/", owner, repo))
		parts := strings.Split(rest, "/")
		num := parts[0]
		key := fmt.Sprintf("%s/%s#%s", owner, repo, num)
		if len(parts) == 1 && r.Method == http.MethodGet {
			e.mu.Lock()
			var matched *github.Issue
			for _, iss := range e.openIssues[owner+"/"+repo] {
				if fmt.Sprintf("%d", iss.GetNumber()) == num {
					matched = iss
					break
				}
			}
			e.mu.Unlock()
			if matched != nil {
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(matched)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if len(parts) >= 2 && parts[1] == "labels" {
			if r.Method == http.MethodPost {
				var labels []string
				_ = json.NewDecoder(r.Body).Decode(&labels)
				e.mu.Lock()
				e.addedLabels[key] = append(e.addedLabels[key], labels...)
				for _, iss := range e.openIssues[owner+"/"+repo] {
					if fmt.Sprintf("%d", iss.GetNumber()) == num {
						for _, add := range labels {
							exists := false
							for _, existing := range iss.Labels {
								if existing.GetName() == add {
									exists = true
									break
								}
							}
							if !exists {
								ln := add
								iss.Labels = append(iss.Labels, &github.Label{Name: &ln})
							}
						}
					}
				}
				e.mu.Unlock()
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode([]*github.Label{})
				return
			}
			if r.Method == http.MethodDelete && len(parts) == 3 {
				lbl := parts[2]
				e.mu.Lock()
				e.rmLabels[key] = append(e.rmLabels[key], lbl)
				for _, iss := range e.openIssues[owner+"/"+repo] {
					if fmt.Sprintf("%d", iss.GetNumber()) == num {
						var kept []*github.Label
						for _, existing := range iss.Labels {
							if existing.GetName() != lbl {
								kept = append(kept, existing)
							}
						}
						iss.Labels = kept
					}
				}
				e.mu.Unlock()
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{}`)
	})
}

func (e *eurorackTestEnv) envHasWrapperPath(extraEnv []string) bool {
	for _, entry := range extraEnv {
		if strings.HasPrefix(entry, "PATH=") {
			val := strings.TrimPrefix(entry, "PATH=")
			parts := strings.Split(val, string(os.PathListSeparator))
			return len(parts) > 0 && parts[0] == e.wrapperDir
		}
	}
	return false
}

func (e *eurorackTestEnv) indexOfEvent(target string) int {
	for i, ev := range e.recorder.snapshot() {
		if ev == target {
			return i
		}
	}
	return -1
}

func TestRun_Eurorack_HappyPath(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")
	env.openIssues["brotherlogic/synth"] = []*github.Issue{
		makeTestIssue(42, "Morph bass patch overnight", []string{"eurorack-morph"}, true),
	}

	var listCount int32
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			if atomic.AddInt32(&listCount, 1) == 1 {
				return []byte(`[{"id": "synth"}]`), nil
			}
			// After launch, cleanup pass sees synth-42 present.
			return []byte(`[{"id": "synth"}, {"id": "synth-42"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			if len(args) >= 3 && strings.Contains(args[2], "{{.ID}}") {
				return []byte(""), nil
			}
			return []byte("synth|sh.loft.devpod.workspace.id=synth\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			env.mu.Lock()
			env.standardUps = append(env.standardUps, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "ssh" {
			cmdStr := args[len(args)-1]
			if strings.Contains(cmdStr, "tmux send-keys") {
				env.recorder.record("inject_prompt")
				env.mu.Lock()
				env.injected = append(env.injected, cmdStr)
				env.mu.Unlock()
			}
			return []byte("ok"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "delete" {
			env.mu.Lock()
			env.deletes = append(env.deletes, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		return []byte("ok"), nil
	}
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		env.recorder.record("wrapped_devpod_up")
		env.mu.Lock()
		env.wrappedUps = append(env.wrappedUps, name+" "+strings.Join(args, " "))
		env.wrappedEnvs = append(env.wrappedEnvs, append([]string(nil), extraEnv...))
		env.mu.Unlock()
		return []byte("ok"), nil
	}

	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}

	// Verify exact sequence: TurnOn -> WaitForUSBMIDIOut -> CheckAudioInput -> wrapped devpod up -> inject prompt.
	wantOrder := []string{"turn_on", "wait_midi", "check_audio", "wrapped_devpod_up", "inject_prompt"}
	gotEvents := env.recorder.snapshot()
	if len(gotEvents) != len(wantOrder) {
		t.Fatalf("unexpected event sequence: got %v, want %v", gotEvents, wantOrder)
	}
	for i := range wantOrder {
		if gotEvents[i] != wantOrder[i] {
			t.Errorf("event[%d] = %q, want %q (all: %v)", i, gotEvents[i], wantOrder[i], gotEvents)
		}
	}

	env.mu.Lock()
	if len(env.standardUps) != 0 {
		t.Errorf("expected no standard devpod up calls, got %v", env.standardUps)
	}
	if len(env.wrappedUps) != 1 || !strings.Contains(env.wrappedUps[0], "synth-42") {
		t.Errorf("expected 1 wrapped devpod up for synth-42, got %v", env.wrappedUps)
	}
	if len(env.wrappedEnvs) != 1 || !env.envHasWrapperPath(env.wrappedEnvs[0]) {
		t.Errorf("expected wrapper dir %q prepended to PATH, got %v", env.wrapperDir, env.wrappedEnvs)
	}
	if env.cleanupCnt != 1 {
		t.Errorf("expected wrapper cleanup called once, got %d", env.cleanupCnt)
	}
	if len(env.injected) != 1 || !strings.Contains(env.injected[0], "brotherlogic/eurorack") {
		t.Errorf("expected brotherlogic/eurorack prompt injected, got %v", env.injected)
	}
	if len(env.deletes) != 0 {
		t.Errorf("expected open eurorack- container not to be deleted in cleanup pass, got deletes=%v", env.deletes)
	}
	labels := append([]string(nil), env.addedLabels["brotherlogic/synth#42"]...)
	env.mu.Unlock()

	if len(labels) != 2 || labels[0] != "container-creating" || labels[1] != "container-ready" {
		t.Errorf("expected labels [container-creating container-ready], got %v", labels)
	}

	if !env.manager.IsHealthy("synth-42") {
		t.Errorf("expected synth-42 to be marked healthy in eurorackManager, active=%+v", env.manager.Active())
	}
	reloaded := eurorack.NewManager(filepath.Join(env.configDir, "eurorack_state.json"))
	if err := reloaded.Load(); err != nil {
		t.Fatalf("failed to reload eurorack_state.json: %v", err)
	}
	if !reloaded.IsHealthy("synth-42") {
		t.Errorf("expected persisted eurorack_state.json to record synth-42 healthy, got %+v", reloaded.Active())
	}

	cached, ok := globalCache.Get("synth-42")
	if !ok {
		t.Fatalf("expected synth-42 in globalCache")
	}
	if !cached.GetIsEurorack() || cached.GetState() != proto.State_DCM_READY {
		t.Errorf("expected cached synth-42 IsEurorack=true & State=DCM_READY, got IsEurorack=%v State=%v", cached.GetIsEurorack(), cached.GetState())
	}
}

func TestRun_Eurorack_DualEurorackAndSeraphineLabels(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")
	env.openIssues["brotherlogic/synth"] = []*github.Issue{
		makeTestIssue(77, "Dual labeled issue", []string{"eurorack-morph", "seraphine-ready-to-implement"}, true),
	}

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "synth"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			if len(args) >= 3 && strings.Contains(args[2], "{{.ID}}") {
				return []byte(""), nil
			}
			return []byte("synth|sh.loft.devpod.workspace.id=synth\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			env.mu.Lock()
			env.standardUps = append(env.standardUps, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "ssh" {
			cmdStr := args[len(args)-1]
			if strings.Contains(cmdStr, "tmux send-keys") {
				env.mu.Lock()
				env.injected = append(env.injected, cmdStr)
				env.mu.Unlock()
			}
			return []byte("ok"), nil
		}
		return []byte("ok"), nil
	}
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		env.mu.Lock()
		env.wrappedUps = append(env.wrappedUps, name+" "+strings.Join(args, " "))
		env.wrappedEnvs = append(env.wrappedEnvs, append([]string(nil), extraEnv...))
		env.mu.Unlock()
		return []byte("ok"), nil
	}

	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}

	env.mu.Lock()
	stdCount := len(env.standardUps)
	wrapCount := len(env.wrappedUps)
	injected := append([]string(nil), env.injected...)
	env.mu.Unlock()

	if stdCount != 0 {
		t.Errorf("expected 0 standard devpod up calls for dual-labeled issue, got %d", stdCount)
	}
	if wrapCount != 1 {
		t.Errorf("expected exactly 1 wrapped devpod up call for dual-labeled issue, got %d", wrapCount)
	}
	if len(injected) != 1 || !strings.Contains(injected[0], "brotherlogic/eurorack") || strings.Contains(injected[0], "brotherlogic/seraphine") {
		t.Errorf("expected brotherlogic/eurorack prompt only, got %v", injected)
	}
	if !env.manager.IsHealthy("synth-77") {
		t.Errorf("expected synth-77 healthy in eurorackManager")
	}
	if cached, ok := globalCache.Get("synth-77"); !ok || !cached.GetIsEurorack() {
		t.Errorf("expected cached synth-77 with IsEurorack=true, got ok=%v cfg=%+v", ok, cached)
	}
}

func TestRun_Eurorack_UnassignedIssueIgnored(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")
	env.openIssues["brotherlogic/synth"] = []*github.Issue{
		makeTestIssue(15, "Unassigned eurorack issue", []string{"eurorack-morph"}, false),
	}

	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			return []byte(`[{"id": "synth"}]`), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("synth|sh.loft.devpod.workspace.id=synth\n"), nil
		}
		if name == devpodExe && len(args) > 0 && args[0] == "up" {
			env.mu.Lock()
			env.standardUps = append(env.standardUps, strings.Join(args, " "))
			env.mu.Unlock()
		}
		return []byte("ok"), nil
	}
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		env.mu.Lock()
		env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
		env.mu.Unlock()
		return []byte("ok"), nil
	}

	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}

	onCalls, offCalls := env.power.counts()
	midiCalls, audioCalls := env.probe.counts()
	if onCalls != 0 || offCalls != 0 || midiCalls != 0 || audioCalls != 0 {
		t.Errorf("expected zero HA/probe calls, got on=%d off=%d midi=%d audio=%d", onCalls, offCalls, midiCalls, audioCalls)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.standardUps) != 0 || len(env.wrappedUps) != 0 {
		t.Errorf("expected zero devpod up calls, got std=%v wrap=%v", env.standardUps, env.wrappedUps)
	}
	if len(env.addedLabels) != 0 || len(env.rmLabels) != 0 {
		t.Errorf("expected zero label updates, got added=%v removed=%v", env.addedLabels, env.rmLabels)
	}
	if env.manager.Active() != nil {
		t.Errorf("expected no active eurorack state, got %+v", env.manager.Active())
	}
}

func TestRun_Eurorack_ConcurrentExclusivitySameRepoAndAcrossRepos(t *testing.T) {
	t.Run("same_repo", func(t *testing.T) {
		env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
		env.registerRepoGitHubHandlers("brotherlogic", "synth")
		env.openIssues["brotherlogic/synth"] = []*github.Issue{
			makeTestIssue(101, "First eurorack task", []string{"eurorack-a"}, true),
			makeTestIssue(102, "Second eurorack task", []string{"eurorack-b"}, true),
		}

		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				return []byte(`[{"id": "synth"}]`), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				if len(args) >= 3 && strings.Contains(args[2], "{{.ID}}") {
					return []byte(""), nil
				}
				return []byte("synth|sh.loft.devpod.workspace.id=synth\n"), nil
			}
			return []byte("ok"), nil
		}
		commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
			env.mu.Lock()
			env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}

		cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("first run error: %v", err)
		}

		onCalls, _ := env.power.counts()
		if onCalls != 1 {
			t.Fatalf("expected exactly 1 TurnOn call, got %d", onCalls)
		}
		env.mu.Lock()
		if len(env.wrappedUps) != 1 || !strings.Contains(env.wrappedUps[0], "synth-101") {
			t.Fatalf("expected only synth-101 launched, got %v", env.wrappedUps)
		}
		if len(env.addedLabels["brotherlogic/synth#102"]) != 0 {
			t.Fatalf("expected second issue #102 labels untouched, got %v", env.addedLabels["brotherlogic/synth#102"])
		}
		env.mu.Unlock()

		// Free the slot and remove issue 101 so issue 102 can launch on the next cycle.
		if err := env.manager.Clear(); err != nil {
			t.Fatalf("failed to clear manager: %v", err)
		}
		env.mu.Lock()
		env.openIssues["brotherlogic/synth"] = []*github.Issue{
			makeTestIssue(102, "Second eurorack task", []string{"eurorack-b"}, true),
		}
		env.mu.Unlock()

		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("second run error: %v", err)
		}
		onCalls, _ = env.power.counts()
		if onCalls != 2 {
			t.Fatalf("expected 2 TurnOn calls after slot freed, got %d", onCalls)
		}
		env.mu.Lock()
		if len(env.wrappedUps) != 2 || !strings.Contains(env.wrappedUps[1], "synth-102") {
			t.Fatalf("expected synth-102 launched on second run, got %v", env.wrappedUps)
		}
		env.mu.Unlock()
	})

	t.Run("cross_repo", func(t *testing.T) {
		env := newEurorackTestEnv(t, []string{"brotherlogic/repo-a", "brotherlogic/repo-b"})
		env.registerRepoGitHubHandlers("brotherlogic", "repo-a")
		env.registerRepoGitHubHandlers("brotherlogic", "repo-b")
		env.openIssues["brotherlogic/repo-a"] = []*github.Issue{
			makeTestIssue(201, "Repo A eurorack task", []string{"eurorack-a"}, true),
		}
		env.openIssues["brotherlogic/repo-b"] = []*github.Issue{
			makeTestIssue(202, "Repo B eurorack task", []string{"eurorack-b"}, true),
		}

		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				return []byte(`[{"id": "repo-a"}, {"id": "repo-b"}]`), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				if len(args) >= 3 && strings.Contains(args[2], "{{.ID}}") {
					return []byte(""), nil
				}
				return []byte("repo-a|sh.loft.devpod.workspace.id=repo-a\nrepo-b|sh.loft.devpod.workspace.id=repo-b\n"), nil
			}
			return []byte("ok"), nil
		}
		commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
			env.mu.Lock()
			env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}

		cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5, maxConcurrency: 4}
		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("unexpected run error: %v", err)
		}

		onCalls, _ := env.power.counts()
		if onCalls != 1 {
			t.Fatalf("expected exactly 1 TurnOn across repos, got %d", onCalls)
		}
		env.mu.Lock()
		wrapCount := len(env.wrappedUps)
		labelsA := len(env.addedLabels["brotherlogic/repo-a#201"])
		labelsB := len(env.addedLabels["brotherlogic/repo-b#202"])
		env.mu.Unlock()

		if wrapCount != 1 {
			t.Fatalf("expected exactly 1 wrapped devpod up across repos, got %d (%v)", wrapCount, env.wrappedUps)
		}
		if (labelsA == 0) == (labelsB == 0) {
			t.Fatalf("expected exactly one issue to be untouched, got labelsA=%d labelsB=%d", labelsA, labelsB)
		}
	})
}

func TestRun_Eurorack_PowerOnAndMIDITimeout_AbortAndSkipRetry(t *testing.T) {
	cases := []struct {
		name      string
		turnOnErr error
		midiErr   error
		wantStage string
	}{
		{
			name:      "turn_on_error",
			turnOnErr: errors.New("HA unreachable"),
			wantStage: "HA unreachable",
		},
		{
			name:      "midi_timeout",
			midiErr:   fmt.Errorf("timed out waiting for USB MIDI output: %w", context.DeadlineExceeded),
			wantStage: "USB MIDI",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
			env.registerRepoGitHubHandlers("brotherlogic", "synth")
			env.registerRepoGitHubHandlers("brotherlogic", "eurorack")
			env.power.turnOnErr = tc.turnOnErr
			env.probe.midiErr = tc.midiErr
			env.openIssues["brotherlogic/synth"] = []*github.Issue{
				makeTestIssue(301, "Power gate failure", []string{"eurorack-morph"}, true),
			}

			commandRunner = func(name string, args ...string) ([]byte, error) {
				if name == devpodExe && len(args) > 0 && args[0] == "list" {
					return []byte(`[{"id": "synth"}]`), nil
				}
				if name == "docker" && len(args) > 0 && args[0] == "ps" {
					return []byte("synth|sh.loft.devpod.workspace.id=synth\n"), nil
				}
				return []byte("ok"), nil
			}
			commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
				env.mu.Lock()
				env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
				env.mu.Unlock()
				return []byte("ok"), nil
			}

			cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
			if err := run(context.Background(), cfg); err != nil {
				t.Fatalf("first run error: %v", err)
			}

			_, audioCalls := env.probe.counts()
			if audioCalls != 0 {
				t.Errorf("expected CheckAudioInput not called on power-on/MIDI failure, got %d", audioCalls)
			}
			if env.manager.Active() != nil {
				t.Errorf("expected slot released after failure, got %+v", env.manager.Active())
			}

			env.mu.Lock()
			if len(env.wrappedUps) != 0 {
				t.Errorf("expected no devpod up on power-on/MIDI failure, got %v", env.wrappedUps)
			}
			labels := append([]string(nil), env.addedLabels["brotherlogic/synth#301"]...)
			created := append([]*github.IssueRequest(nil), env.created["brotherlogic/eurorack"]...)
			env.mu.Unlock()

			if len(labels) == 0 || labels[len(labels)-1] != "container-failed" {
				t.Errorf("expected container-failed label, got %v", labels)
			}
			if len(created) != 1 || created[0].GetTitle() != eurorackPowerOnFailedTitle {
				t.Fatalf("expected 1 %q issue in brotherlogic/eurorack, got %+v", eurorackPowerOnFailedTitle, created)
			}
			if !strings.Contains(created[0].GetBody(), tc.wantStage) {
				t.Errorf("expected failure body to mention %q, got:\n%s", tc.wantStage, created[0].GetBody())
			}

			onAfterFirst, _ := env.power.counts()

			// Second poll cycle: issue now carries container-failed -> must skip immediately.
			if err := run(context.Background(), cfg); err != nil {
				t.Fatalf("second run error: %v", err)
			}

			onAfterSecond, _ := env.power.counts()
			if onAfterSecond != onAfterFirst {
				t.Errorf("expected no HA TurnOn call on retry cycle with container-failed: before=%d after=%d", onAfterFirst, onAfterSecond)
			}
			env.mu.Lock()
			createdAfter := len(env.created["brotherlogic/eurorack"])
			upsAfter := len(env.wrappedUps)
			env.mu.Unlock()
			if createdAfter != 1 {
				t.Errorf("expected no duplicate failure issues on retry cycle, got %d", createdAfter)
			}
			if upsAfter != 0 {
				t.Errorf("expected no devpod up on retry cycle, got %d", upsAfter)
			}
		})
	}
}

func TestRun_Eurorack_NonHAFailures_LeaveSwitchUntouched(t *testing.T) {
	cases := []struct {
		name        string
		audioErr    error
		devpodUpErr error
		injectErr   error
		wantDelete  bool
	}{
		{
			name:       "audio_input_error",
			audioErr:   errors.New("no ALSA capture device found"),
			wantDelete: false,
		},
		{
			name:        "devpod_up_error",
			devpodUpErr: errors.New("docker run failed"),
			wantDelete:  true,
		},
		{
			name:       "prompt_injection_error",
			injectErr:  errors.New("tmux send-keys failed"),
			wantDelete: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
			env.registerRepoGitHubHandlers("brotherlogic", "synth")
			env.registerRepoGitHubHandlers("brotherlogic", "eurorack")
			env.probe.audioErr = tc.audioErr
			env.openIssues["brotherlogic/synth"] = []*github.Issue{
				makeTestIssue(401, "Non HA failure", []string{"eurorack-morph"}, true),
			}

			commandRunner = func(name string, args ...string) ([]byte, error) {
				if name == devpodExe && len(args) > 0 && args[0] == "list" {
					return []byte(`[{"id": "synth"}]`), nil
				}
				if name == "docker" && len(args) > 0 && args[0] == "ps" {
					if len(args) >= 3 && strings.Contains(args[2], "{{.ID}}") {
						return []byte(""), nil
					}
					return []byte("synth|sh.loft.devpod.workspace.id=synth\n"), nil
				}
				if name == devpodExe && len(args) > 0 && args[0] == "delete" {
					env.mu.Lock()
					env.deletes = append(env.deletes, strings.Join(args, " "))
					env.mu.Unlock()
					return []byte("ok"), nil
				}
				if name == devpodExe && len(args) > 0 && args[0] == "ssh" {
					cmdStr := args[len(args)-1]
					if tc.injectErr != nil && strings.Contains(cmdStr, "tmux send-keys") {
						return []byte("send error"), tc.injectErr
					}
					if strings.Contains(cmdStr, "cat /tmp/token_usage.json") {
						return []byte(`{"total_tokens": 10}`), nil
					}
					return []byte("ok"), nil
				}
				return []byte("ok"), nil
			}
			commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
				env.mu.Lock()
				env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
				env.mu.Unlock()
				if tc.devpodUpErr != nil {
					return []byte("up failed output"), tc.devpodUpErr
				}
				return []byte("ok"), nil
			}

			cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
			if err := run(context.Background(), cfg); err != nil {
				t.Fatalf("unexpected run error: %v", err)
			}

			_, offCalls := env.power.counts()
			if offCalls != 0 {
				t.Errorf("expected HA TurnOff NOT called on %s, got %d", tc.name, offCalls)
			}
			if env.manager.Active() != nil {
				t.Errorf("expected slot released on %s, got %+v", tc.name, env.manager.Active())
			}

			env.mu.Lock()
			deletes := append([]string(nil), env.deletes...)
			labels := append([]string(nil), env.addedLabels["brotherlogic/synth#401"]...)
			startupIssues := append([]*github.IssueRequest(nil), env.created["brotherlogic/synth"]...)
			eurorackIssues := append([]*github.IssueRequest(nil), env.created["brotherlogic/eurorack"]...)
			env.mu.Unlock()

			if tc.wantDelete && len(deletes) != 1 {
				t.Errorf("expected container deleted once on %s, got %v", tc.name, deletes)
			}
			if !tc.wantDelete && len(deletes) != 0 {
				t.Errorf("expected no container deletion on %s, got %v", tc.name, deletes)
			}
			if len(labels) == 0 || labels[len(labels)-1] != "container-failed" {
				t.Errorf("expected final added label container-failed on %s, got %v", tc.name, labels)
			}
			if len(startupIssues) != 1 || startupIssues[0].GetTitle() != "Issue Container Startup Failed" {
				t.Errorf("expected reportStartupFailure issue in brotherlogic/synth on %s, got %+v", tc.name, startupIssues)
			}
			if len(eurorackIssues) != 0 {
				t.Errorf("expected no Eurorack power-on failure issue on %s, got %+v", tc.name, eurorackIssues)
			}
		})
	}
}

func TestRun_Eurorack_SHAChangeRecreation(t *testing.T) {
	cases := []struct {
		name           string
		audioErr       error
		devpodUpErr    error
		wantFailureRep bool
	}{
		{name: "success"},
		{name: "audio_check_failure", audioErr: errors.New("audio disconnected"), wantFailureRep: true},
		{name: "devpod_up_failure", devpodUpErr: errors.New("recreate up failed"), wantFailureRep: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
			env.openIssues["brotherlogic/synth"] = []*github.Issue{
				makeTestIssue(501, "Active eurorack run", []string{"eurorack-morph", "container-ready"}, true),
			}

			// Pre-populate stale SHA for active container synth-501.
			staleSHAs := map[string]string{"synth-501": "devcontainer.json:oldsha"}
			if err := saveTrackedSHAs(staleSHAs); err != nil {
				t.Fatalf("failed to seed tracked_shas.json: %v", err)
			}

			// Return a new devcontainer.json SHA.
			env.devcontainerJSON = `{"image":"mcr.microsoft.com/devcontainers/base:ubuntu"}`
			env.devcontainerSHA = "newsha123"
			env.registerRepoGitHubHandlers("brotherlogic", "synth")

			env.probe.audioErr = tc.audioErr

			commandRunner = func(name string, args ...string) ([]byte, error) {
				if name == devpodExe && len(args) > 0 && args[0] == "list" {
					return []byte(`[{"id": "synth"}, {"id": "synth-501"}]`), nil
				}
				if name == "docker" && len(args) > 0 && args[0] == "ps" {
					if len(args) >= 3 && strings.Contains(args[2], "{{.ID}}") {
						return []byte(""), nil
					}
					return []byte("synth|sh.loft.devpod.workspace.id=synth\nsynth-501|sh.loft.devpod.workspace.id=synth-501\n"), nil
				}
				if name == devpodExe && len(args) > 0 && args[0] == "up" {
					env.mu.Lock()
					env.standardUps = append(env.standardUps, strings.Join(args, " "))
					env.mu.Unlock()
					return []byte("ok"), nil
				}
				if name == devpodExe && len(args) > 0 && args[0] == "delete" {
					env.mu.Lock()
					env.deletes = append(env.deletes, strings.Join(args, " "))
					env.mu.Unlock()
					return []byte("ok"), nil
				}
				if name == devpodExe && len(args) > 0 && args[0] == "ssh" {
					cmdStr := args[len(args)-1]
					if strings.Contains(cmdStr, "tmux send-keys") {
						env.mu.Lock()
						env.injected = append(env.injected, cmdStr)
						env.mu.Unlock()
					}
					if strings.Contains(cmdStr, "cat /tmp/token_usage.json") {
						return []byte(`{"total_tokens": 5}`), nil
					}
					return []byte("ok"), nil
				}
				return []byte("ok"), nil
			}
			commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
				env.mu.Lock()
				env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
				env.wrappedEnvs = append(env.wrappedEnvs, append([]string(nil), extraEnv...))
				env.mu.Unlock()
				if tc.devpodUpErr != nil {
					return []byte("recreate failed"), tc.devpodUpErr
				}
				return []byte("ok"), nil
			}

			cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
			if err := run(context.Background(), cfg); err != nil {
				t.Fatalf("unexpected run error: %v", err)
			}

			// Reconcile should have adopted synth-501 and marked it IsEurorack in cache.
			if !env.manager.IsActive("synth-501") {
				t.Errorf("expected synth-501 reconciled as active eurorack container")
			}
			onCalls, offCalls := env.power.counts()
			if onCalls != 0 || offCalls != 0 {
				t.Errorf("expected no HA TurnOn/TurnOff during recreation, got on=%d off=%d", onCalls, offCalls)
			}
			midiCalls, audioCalls := env.probe.counts()
			if midiCalls != 1 || audioCalls != 1 {
				t.Errorf("expected MIDI & audio checked once during recreation, got midi=%d audio=%d", midiCalls, audioCalls)
			}

			env.mu.Lock()
			stdUps := len(env.standardUps)
			wrapUps := append([]string(nil), env.wrappedUps...)
			wrapEnvs := append([][]string(nil), env.wrappedEnvs...)
			injected := append([]string(nil), env.injected...)
			deletes := append([]string(nil), env.deletes...)
			startupIssues := append([]*github.IssueRequest(nil), env.created["brotherlogic/synth"]...)
			env.mu.Unlock()

			if stdUps != 0 {
				t.Errorf("expected no standard devpod up during eurorack recreation, got %d", stdUps)
			}

			cached, ok := globalCache.Get("synth-501")
			if !ok || !cached.GetIsEurorack() {
				t.Errorf("expected cached synth-501 to preserve IsEurorack=true, got ok=%v cfg=%+v", ok, cached)
			}

			if tc.wantFailureRep {
				if len(startupIssues) != 1 || startupIssues[0].GetTitle() != "Issue Container Startup Failed" {
					t.Errorf("expected reportStartupFailure on %s, got %+v", tc.name, startupIssues)
				}
				if tc.audioErr != nil && len(deletes) != 0 {
					t.Errorf("expected existing container not deleted when audio check fails before recreate, got %v", deletes)
				}
				return
			}

			if len(wrapUps) != 1 || !strings.Contains(wrapUps[0], "synth-501") {
				t.Fatalf("expected 1 wrapped devpod up for synth-501, got %v", wrapUps)
			}
			if len(wrapEnvs) != 1 || !env.envHasWrapperPath(wrapEnvs[0]) {
				t.Errorf("expected wrapper dir prepended to PATH on recreate, got %v", wrapEnvs)
			}
			if len(injected) != 1 || !strings.Contains(injected[0], "brotherlogic/eurorack") {
				t.Errorf("expected brotherlogic/eurorack prompt injected on recreate, got %v", injected)
			}
		})
	}
}

func formatDevpodWorkspaceList(ws []DevpodWorkspace) []byte {
	data, _ := json.Marshal(ws)
	return data
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func hasSlicePrefix(slice []string, substr string) bool {
	for _, s := range slice {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

func TestRun_Eurorack_HibernationSkipsActiveEurorackAtCap(t *testing.T) {
	t.Run("active_eurorack_skipped_at_cap", func(t *testing.T) {
		env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
		env.registerRepoGitHubHandlers("brotherlogic", "synth")

		if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
			t.Fatal("failed to seed active eurorack slot")
		}
		if err := env.manager.MarkHealthy("synth-42"); err != nil {
			t.Fatalf("failed to mark eurorack healthy: %v", err)
		}

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		iss42 := makeTestIssue(42, "Active eurorack session", []string{"eurorack-morph", "container-ready"}, true)
		iss42.UpdatedAt = &github.Timestamp{Time: now.Add(-3 * time.Hour)}
		iss10 := makeTestIssue(10, "Old seraphine issue", []string{"seraphine-solve", "container-ready"}, true)
		iss10.UpdatedAt = &github.Timestamp{Time: now.Add(-2 * time.Hour)}
		iss11 := makeTestIssue(11, "New seraphine issue", []string{"seraphine-solve", "container-ready"}, true)
		iss11.UpdatedAt = &github.Timestamp{Time: now.Add(-1 * time.Hour)}
		env.openIssues["brotherlogic/synth"] = []*github.Issue{iss42, iss10, iss11}

		workspaces := []DevpodWorkspace{
			{ID: "synth"},
			{ID: "synth-42"},
			{ID: "synth-10"},
			{ID: "synth-11"},
		}
		var stopMu sync.Mutex
		var stops []string

		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				return formatDevpodWorkspaceList(workspaces), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return []byte(
					"synth|sh.loft.devpod.workspace.id=synth\n" +
						"synth-42|sh.loft.devpod.workspace.id=synth-42\n" +
						"synth-10|sh.loft.devpod.workspace.id=synth-10\n" +
						"synth-11|sh.loft.devpod.workspace.id=synth-11\n",
				), nil
			}
			if name == devpodExe && len(args) > 1 && args[0] == "stop" {
				stopMu.Lock()
				stops = append(stops, args[1])
				stopMu.Unlock()
				return []byte("ok"), nil
			}
			if name == devpodExe && len(args) > 0 && args[0] == "delete" {
				env.mu.Lock()
				env.deletes = append(env.deletes, strings.Join(args, " "))
				env.mu.Unlock()
				return []byte("ok"), nil
			}
			return []byte("ok"), nil
		}

		cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 1}
		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("unexpected run error: %v", err)
		}

		stopMu.Lock()
		gotStops := append([]string(nil), stops...)
		stopMu.Unlock()

		if containsStr(gotStops, "synth-42") {
			t.Errorf("expected active eurorack container synth-42 NOT to be hibernated, got stops=%v", gotStops)
		}
		if !containsStr(gotStops, "synth-10") {
			t.Errorf("expected oldest seraphine container synth-10 to be hibernated, got stops=%v", gotStops)
		}
		if containsStr(gotStops, "synth-11") {
			t.Errorf("expected newest seraphine container synth-11 NOT to be hibernated at cap=1, got stops=%v", gotStops)
		}

		env.mu.Lock()
		lbl42 := append([]string(nil), env.addedLabels["brotherlogic/synth#42"]...)
		lbl10 := append([]string(nil), env.addedLabels["brotherlogic/synth#10"]...)
		env.mu.Unlock()

		if containsStr(lbl42, "container-asleep") {
			t.Errorf("expected synth-42 NOT labeled container-asleep, got %v", lbl42)
		}
		if !containsStr(lbl10, "container-asleep") {
			t.Errorf("expected synth-10 labeled container-asleep, got %v", lbl10)
		}

		_, offCalls := env.power.counts()
		if offCalls != 0 {
			t.Errorf("expected TurnOff not called during hibernation pass, got %d", offCalls)
		}
		if !env.manager.IsActive("synth-42") || !env.manager.IsHealthy("synth-42") {
			t.Errorf("expected synth-42 to remain active and healthy, got active=%v healthy=%v", env.manager.IsActive("synth-42"), env.manager.IsHealthy("synth-42"))
		}
	})

	t.Run("eurorack_label_skipped_even_if_not_tracked_active", func(t *testing.T) {
		env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
		env.registerRepoGitHubHandlers("brotherlogic", "synth")

		// Intentionally track a different container as active so synth-44 is only identified via isEurorackIssue(res.issue).
		if !env.manager.TryAcquire("other-99", "brotherlogic/other", 99) {
			t.Fatal("failed to seed other active slot")
		}

		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		iss44 := makeTestIssue(44, "Unregistered eurorack issue", []string{"eurorack-test", "container-ready"}, true)
		iss44.UpdatedAt = &github.Timestamp{Time: now.Add(-3 * time.Hour)}
		iss10 := makeTestIssue(10, "Old seraphine issue", []string{"seraphine-solve", "container-ready"}, true)
		iss10.UpdatedAt = &github.Timestamp{Time: now.Add(-2 * time.Hour)}
		iss11 := makeTestIssue(11, "New seraphine issue", []string{"seraphine-solve", "container-ready"}, true)
		iss11.UpdatedAt = &github.Timestamp{Time: now.Add(-1 * time.Hour)}
		env.openIssues["brotherlogic/synth"] = []*github.Issue{iss44, iss10, iss11}

		workspaces := []DevpodWorkspace{
			{ID: "synth"},
			{ID: "synth-44"},
			{ID: "synth-10"},
			{ID: "synth-11"},
		}
		var stopMu sync.Mutex
		var stops []string

		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				return formatDevpodWorkspaceList(workspaces), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return []byte(
					"synth|sh.loft.devpod.workspace.id=synth\n" +
						"synth-44|sh.loft.devpod.workspace.id=synth-44\n" +
						"synth-10|sh.loft.devpod.workspace.id=synth-10\n" +
						"synth-11|sh.loft.devpod.workspace.id=synth-11\n",
				), nil
			}
			if name == devpodExe && len(args) > 1 && args[0] == "stop" {
				stopMu.Lock()
				stops = append(stops, args[1])
				stopMu.Unlock()
				return []byte("ok"), nil
			}
			return []byte("ok"), nil
		}

		cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 1}
		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("unexpected run error: %v", err)
		}

		stopMu.Lock()
		gotStops := append([]string(nil), stops...)
		stopMu.Unlock()

		if containsStr(gotStops, "synth-44") {
			t.Errorf("expected eurorack-labeled container synth-44 NOT to be hibernated, got stops=%v", gotStops)
		}
		if !containsStr(gotStops, "synth-10") {
			t.Errorf("expected oldest seraphine container synth-10 to be hibernated, got stops=%v", gotStops)
		}

		env.mu.Lock()
		lbl44 := append([]string(nil), env.addedLabels["brotherlogic/synth#44"]...)
		env.mu.Unlock()
		if containsStr(lbl44, "container-asleep") {
			t.Errorf("expected synth-44 NOT labeled container-asleep, got %v", lbl44)
		}
	})
}

func TestRun_Eurorack_HealthyTeardownOnIssueClose(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")

	statePath := filepath.Join(env.configDir, "eurorack_state.json")
	if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
		t.Fatal("failed to seed active eurorack slot")
	}
	if err := env.manager.MarkHealthy("synth-42"); err != nil {
		t.Fatalf("failed to mark healthy: %v", err)
	}

	iss := makeTestIssue(42, "Finished overnight morph", []string{"eurorack-morph", "container-ready"}, true)
	closed := "closed"
	iss.State = &closed
	env.openIssues["brotherlogic/synth"] = []*github.Issue{iss}

	var mu sync.Mutex
	deleted := false
	var stops []string
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			mu.Lock()
			isDeleted := deleted
			mu.Unlock()
			if isDeleted {
				return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}}), nil
			}
			return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}, {ID: "synth-42"}}), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("synth|sh.loft.devpod.workspace.id=synth\nsynth-42|sh.loft.devpod.workspace.id=synth-42\n"), nil
		}
		if name == devpodExe && len(args) > 1 && args[0] == "stop" {
			mu.Lock()
			stops = append(stops, args[1])
			mu.Unlock()
			return []byte("ok"), nil
		}
		if name == devpodExe && len(args) > 1 && args[0] == "delete" {
			mu.Lock()
			if args[1] == "synth-42" {
				deleted = true
			}
			mu.Unlock()
			env.mu.Lock()
			env.deletes = append(env.deletes, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		return []byte("ok"), nil
	}

	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}

	onCalls, offCalls := env.power.counts()
	if onCalls != 0 || offCalls != 1 {
		t.Errorf("expected TurnOn=0 TurnOff=1 on healthy closure teardown, got on=%d off=%d", onCalls, offCalls)
	}

	mu.Lock()
	gotStops := append([]string(nil), stops...)
	mu.Unlock()
	if !containsStr(gotStops, "synth-42") {
		t.Errorf("expected synth-42 stopped, got %v", gotStops)
	}

	env.mu.Lock()
	gotDeletes := append([]string(nil), env.deletes...)
	env.mu.Unlock()
	if !hasSlicePrefix(gotDeletes, "synth-42") {
		t.Errorf("expected synth-42 deleted, got %v", gotDeletes)
	}

	if env.manager.IsActive("synth-42") || env.manager.Active() != nil {
		t.Errorf("expected eurorackManager state cleared, got %+v", env.manager.Active())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s removed after teardown, got err=%v", statePath, err)
	}
}

func TestRun_Eurorack_HealthyTeardownOnLabelRemoval(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")

	statePath := filepath.Join(env.configDir, "eurorack_state.json")
	if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
		t.Fatal("failed to seed active eurorack slot")
	}
	if err := env.manager.MarkHealthy("synth-42"); err != nil {
		t.Fatalf("failed to mark healthy: %v", err)
	}

	// Open issue still has seraphine-solve, but eurorack- label was removed.
	env.openIssues["brotherlogic/synth"] = []*github.Issue{
		makeTestIssue(42, "Dual label issue after eurorack removed", []string{"seraphine-solve", "container-ready"}, true),
	}

	var mu sync.Mutex
	deleted := false
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			mu.Lock()
			isDeleted := deleted
			mu.Unlock()
			if isDeleted {
				return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}}), nil
			}
			return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}, {ID: "synth-42"}}), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("synth|sh.loft.devpod.workspace.id=synth\nsynth-42|sh.loft.devpod.workspace.id=synth-42\n"), nil
		}
		if name == devpodExe && len(args) > 1 && args[0] == "delete" {
			mu.Lock()
			if args[1] == "synth-42" {
				deleted = true
			}
			mu.Unlock()
			env.mu.Lock()
			env.deletes = append(env.deletes, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		return []byte("ok"), nil
	}

	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("unexpected run error: %v", err)
	}

	onCalls, offCalls := env.power.counts()
	if onCalls != 0 || offCalls != 1 {
		t.Errorf("expected TurnOn=0 TurnOff=1 when eurorack- label removed despite seraphine- remaining, got on=%d off=%d", onCalls, offCalls)
	}
	env.mu.Lock()
	gotDeletes := append([]string(nil), env.deletes...)
	env.mu.Unlock()
	if !hasSlicePrefix(gotDeletes, "synth-42") {
		t.Errorf("expected synth-42 deleted on eurorack- label removal, got %v", gotDeletes)
	}
	if env.manager.IsActive("synth-42") || env.manager.Active() != nil {
		t.Errorf("expected eurorackManager state cleared, got %+v", env.manager.Active())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s removed after teardown, got err=%v", statePath, err)
	}
}

func TestRun_Eurorack_TurnOffErrorFilesDeduplicatedAlertAndCompletesTeardown(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")
	env.registerRepoGitHubHandlers("brotherlogic", "eurorack")

	env.power.turnOffErr = errors.New("HA 503 service unavailable")
	if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
		t.Fatal("failed to seed synth-42")
	}
	if err := env.manager.MarkHealthy("synth-42"); err != nil {
		t.Fatalf("failed to mark synth-42 healthy: %v", err)
	}

	closed := "closed"
	iss42 := makeTestIssue(42, "Closed eurorack issue 42", []string{"eurorack-morph", "container-ready"}, true)
	iss42.State = &closed
	env.openIssues["brotherlogic/synth"] = []*github.Issue{iss42}

	var mu sync.Mutex
	activeWS := map[string]bool{"synth": true, "synth-42": true}
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			mu.Lock()
			var ws []DevpodWorkspace
			for id := range activeWS {
				ws = append(ws, DevpodWorkspace{ID: id})
			}
			mu.Unlock()
			return formatDevpodWorkspaceList(ws), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			mu.Lock()
			var lines []string
			for id := range activeWS {
				lines = append(lines, fmt.Sprintf("%s|sh.loft.devpod.workspace.id=%s", id, id))
			}
			mu.Unlock()
			return []byte(strings.Join(lines, "\n") + "\n"), nil
		}
		if name == devpodExe && len(args) > 1 && args[0] == "delete" {
			mu.Lock()
			delete(activeWS, args[1])
			mu.Unlock()
			env.mu.Lock()
			env.deletes = append(env.deletes, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		return []byte("ok"), nil
	}

	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("run 1 error: %v", err)
	}

	_, offCalls := env.power.counts()
	if offCalls != 1 {
		t.Fatalf("expected 1 TurnOff call on run 1, got %d", offCalls)
	}
	if env.manager.IsActive("synth-42") || env.manager.Active() != nil {
		t.Errorf("expected state cleared even after TurnOff error, got %+v", env.manager.Active())
	}

	env.mu.Lock()
	gotDeletes1 := append([]string(nil), env.deletes...)
	created1 := append([]*github.IssueRequest(nil), env.created["brotherlogic/eurorack"]...)
	env.mu.Unlock()
	if !hasSlicePrefix(gotDeletes1, "synth-42") {
		t.Errorf("expected synth-42 still deleted despite TurnOff error, got %v", gotDeletes1)
	}
	if len(created1) != 1 {
		t.Fatalf("expected 1 power-off alert issue in brotherlogic/eurorack, got %d (%+v)", len(created1), created1)
	}
	if created1[0].GetTitle() != eurorackPowerOffFailedTitle {
		t.Errorf("expected title %q, got %q", eurorackPowerOffFailedTitle, created1[0].GetTitle())
	}
	if created1[0].Labels == nil || !containsStr(*created1[0].Labels, "seraphine-bug") {
		t.Errorf("expected seraphine-bug label on alert issue, got %v", created1[0].Labels)
	}
	body := created1[0].GetBody()
	if !strings.Contains(body, "still be powered on") {
		t.Errorf("expected alert body to warn rack may still be powered on, got: %s", body)
	}
	if !strings.Contains(body, "synth-42") {
		t.Errorf("expected alert body to reference synth-42, got: %s", body)
	}

	// Run 2: deduplication while alert issue remains open.
	if !env.manager.TryAcquire("synth-43", "brotherlogic/synth", 43) {
		t.Fatal("failed to seed synth-43")
	}
	if err := env.manager.MarkHealthy("synth-43"); err != nil {
		t.Fatalf("failed to mark synth-43 healthy: %v", err)
	}
	iss43 := makeTestIssue(43, "Closed eurorack issue 43", []string{"eurorack-morph", "container-ready"}, true)
	iss43.State = &closed
	env.openIssues["brotherlogic/synth"] = []*github.Issue{iss43}
	mu.Lock()
	activeWS["synth-43"] = true
	mu.Unlock()

	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("run 2 error: %v", err)
	}

	_, offCalls = env.power.counts()
	if offCalls != 2 {
		t.Errorf("expected 2 total TurnOff calls after run 2, got %d", offCalls)
	}
	if env.manager.IsActive("synth-43") || env.manager.Active() != nil {
		t.Errorf("expected state cleared after run 2, got %+v", env.manager.Active())
	}
	env.mu.Lock()
	gotDeletes2 := append([]string(nil), env.deletes...)
	created2 := append([]*github.IssueRequest(nil), env.created["brotherlogic/eurorack"]...)
	env.mu.Unlock()
	if !hasSlicePrefix(gotDeletes2, "synth-43") {
		t.Errorf("expected synth-43 still deleted despite TurnOff error, got %v", gotDeletes2)
	}
	if len(created2) != 1 {
		t.Errorf("expected deduplicated alert count to remain 1, got %d", len(created2))
	}
}

func TestRun_Eurorack_UnhealthyTeardownDoesNotCallTurnOff(t *testing.T) {
	closed := "closed"
	cases := []struct {
		name  string
		issue *github.Issue
	}{
		{
			name: "issue_closed",
			issue: func() *github.Issue {
				i := makeTestIssue(42, "Failed then closed", []string{"eurorack-morph", "container-failed"}, true)
				i.State = &closed
				return i
			}(),
		},
		{
			name:  "label_removed",
			issue: makeTestIssue(42, "Failed then unlabeled", []string{"seraphine-solve", "container-failed"}, true),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
			env.registerRepoGitHubHandlers("brotherlogic", "synth")
			env.registerRepoGitHubHandlers("brotherlogic", "eurorack")

			// Healthy stays false (simulating prior startup failure).
			if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
				t.Fatal("failed to seed unhealthy active slot")
			}
			env.openIssues["brotherlogic/synth"] = []*github.Issue{tc.issue}

			var mu sync.Mutex
			deleted := false
			commandRunner = func(name string, args ...string) ([]byte, error) {
				if name == devpodExe && len(args) > 0 && args[0] == "list" {
					mu.Lock()
					isDeleted := deleted
					mu.Unlock()
					if isDeleted {
						return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}}), nil
					}
					return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}, {ID: "synth-42"}}), nil
				}
				if name == "docker" && len(args) > 0 && args[0] == "ps" {
					return []byte("synth|sh.loft.devpod.workspace.id=synth\nsynth-42|sh.loft.devpod.workspace.id=synth-42\n"), nil
				}
				if name == devpodExe && len(args) > 1 && args[0] == "delete" {
					mu.Lock()
					if args[1] == "synth-42" {
						deleted = true
					}
					mu.Unlock()
					env.mu.Lock()
					env.deletes = append(env.deletes, strings.Join(args, " "))
					env.mu.Unlock()
					return []byte("ok"), nil
				}
				return []byte("ok"), nil
			}

			cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
			if err := run(context.Background(), cfg); err != nil {
				t.Fatalf("unexpected run error: %v", err)
			}

			_, offCalls := env.power.counts()
			if offCalls != 0 {
				t.Errorf("expected TurnOff NOT called for unhealthy container teardown, got %d", offCalls)
			}
			env.mu.Lock()
			gotDeletes := append([]string(nil), env.deletes...)
			alerts := len(env.created["brotherlogic/eurorack"])
			env.mu.Unlock()
			if !hasSlicePrefix(gotDeletes, "synth-42") {
				t.Errorf("expected unhealthy container synth-42 cleaned up, got %v", gotDeletes)
			}
			if alerts != 0 {
				t.Errorf("expected no power-off failure alert, got %d", alerts)
			}
			if env.manager.IsActive("synth-42") || env.manager.Active() != nil {
				t.Errorf("expected unhealthy state cleared after cleanup, got %+v", env.manager.Active())
			}
		})
	}
}

func TestRun_Eurorack_ExtraCleanupPreservesActiveAndPowersOffWhenTornDown(t *testing.T) {
	t.Run("preserves_active_open_eligible", func(t *testing.T) {
		env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
		env.registerRepoGitHubHandlers("brotherlogic", "synth")

		if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
			t.Fatal("failed to seed synth-42")
		}
		if err := env.manager.MarkHealthy("synth-42"); err != nil {
			t.Fatalf("failed to mark synth-42 healthy: %v", err)
		}
		env.openIssues["brotherlogic/synth"] = []*github.Issue{
			makeTestIssue(42, "Open eurorack run", []string{"eurorack-morph", "container-ready"}, true),
		}
		// Force repo loop listing error so validIssueContainers["synth-42"] is not set by the repo loop.
		listOpenIssuesProvider = func(ctx context.Context, cl *github.Client, owner, repo string) ([]*github.Issue, error) {
			return nil, errors.New("transient list failure")
		}

		commandRunner = func(name string, args ...string) ([]byte, error) {
			if name == devpodExe && len(args) > 0 && args[0] == "list" {
				return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}, {ID: "synth-42"}}), nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return []byte("synth|sh.loft.devpod.workspace.id=synth\nsynth-42|sh.loft.devpod.workspace.id=synth-42\n"), nil
			}
			if name == devpodExe && len(args) > 1 && args[0] == "delete" {
				env.mu.Lock()
				env.deletes = append(env.deletes, strings.Join(args, " "))
				env.mu.Unlock()
				return []byte("ok"), nil
			}
			return []byte("ok"), nil
		}

		cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
		if err := run(context.Background(), cfg); err != nil {
			t.Fatalf("unexpected run error: %v", err)
		}

		env.mu.Lock()
		gotDeletes := append([]string(nil), env.deletes...)
		env.mu.Unlock()
		if hasSlicePrefix(gotDeletes, "synth-42") {
			t.Errorf("expected active open/eligible synth-42 preserved during extra cleanup, got deletes=%v", gotDeletes)
		}
		_, offCalls := env.power.counts()
		if offCalls != 0 {
			t.Errorf("expected TurnOff not called when synth-42 preserved, got %d", offCalls)
		}
		if !env.manager.IsActive("synth-42") {
			t.Errorf("expected synth-42 to remain active")
		}
	})

	for _, tc := range []struct {
		name       string
		turnOffErr error
	}{
		{name: "powers_off_on_extra_cleanup_success"},
		{name: "powers_off_on_extra_cleanup_error_alerts_and_deletes", turnOffErr: errors.New("HA timeout")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// synth is removed from container.list so synth-42 is targeted by extra cleanup.
			env := newEurorackTestEnv(t, []string{"brotherlogic/other"})
			env.registerRepoGitHubHandlers("brotherlogic", "other")
			env.registerRepoGitHubHandlers("brotherlogic", "synth")
			env.registerRepoGitHubHandlers("brotherlogic", "eurorack")
			env.power.turnOffErr = tc.turnOffErr

			if !env.manager.TryAcquire("synth-42", "brotherlogic/synth", 42) {
				t.Fatal("failed to seed synth-42")
			}
			if err := env.manager.MarkHealthy("synth-42"); err != nil {
				t.Fatalf("failed to mark synth-42 healthy: %v", err)
			}

			commandRunner = func(name string, args ...string) ([]byte, error) {
				if name == devpodExe && len(args) > 0 && args[0] == "list" {
					return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "other"}, {ID: "synth-42"}}), nil
				}
				if name == "docker" && len(args) > 0 && args[0] == "ps" {
					return []byte("other|sh.loft.devpod.workspace.id=other\nsynth-42|sh.loft.devpod.workspace.id=synth-42\n"), nil
				}
				if name == devpodExe && len(args) > 1 && args[0] == "delete" {
					env.mu.Lock()
					env.deletes = append(env.deletes, strings.Join(args, " "))
					env.mu.Unlock()
					return []byte("ok"), nil
				}
				return []byte("ok"), nil
			}

			cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
			if err := run(context.Background(), cfg); err != nil {
				t.Fatalf("unexpected run error: %v", err)
			}

			_, offCalls := env.power.counts()
			if offCalls != 1 {
				t.Errorf("expected TurnOff called once during extra cleanup, got %d", offCalls)
			}
			env.mu.Lock()
			gotDeletes := append([]string(nil), env.deletes...)
			alerts := append([]*github.IssueRequest(nil), env.created["brotherlogic/eurorack"]...)
			env.mu.Unlock()
			if !hasSlicePrefix(gotDeletes, "synth-42") {
				t.Errorf("expected synth-42 deleted during extra cleanup, got %v", gotDeletes)
			}
			if env.manager.IsActive("synth-42") || env.manager.Active() != nil {
				t.Errorf("expected state cleared after extra cleanup, got %+v", env.manager.Active())
			}
			if tc.turnOffErr != nil {
				if len(alerts) != 1 || alerts[0].GetTitle() != eurorackPowerOffFailedTitle {
					t.Errorf("expected 1 %q alert, got %+v", eurorackPowerOffFailedTitle, alerts)
				}
			} else if len(alerts) != 0 {
				t.Errorf("expected no alert on TurnOff success, got %+v", alerts)
			}
		})
	}
}

func TestRun_Eurorack_DaemonRestartSimulation(t *testing.T) {
	env := newEurorackTestEnv(t, []string{"brotherlogic/synth"})
	env.registerRepoGitHubHandlers("brotherlogic", "synth")

	statePath := filepath.Join(env.configDir, "eurorack_state.json")
	initialMgr := eurorack.NewManager(statePath)
	if !initialMgr.TryAcquire("synth-42", "brotherlogic/synth", 42) {
		t.Fatal("failed to persist initial active state")
	}
	if err := initialMgr.MarkHealthy("synth-42"); err != nil {
		t.Fatalf("failed to mark initial state healthy: %v", err)
	}

	var freshMgr *eurorack.Manager
	eurorackManagerProvider = func() *eurorack.Manager {
		freshMgr = eurorack.NewManager(statePath)
		return freshMgr
	}

	iss42 := makeTestIssue(42, "Active running eurorack issue", []string{"eurorack-morph", "container-ready"}, true)
	iss43 := makeTestIssue(43, "Second eurorack issue waiting", []string{"eurorack-lead"}, true)
	env.openIssues["brotherlogic/synth"] = []*github.Issue{iss42, iss43}

	var mu sync.Mutex
	deleted42 := false
	commandRunner = func(name string, args ...string) ([]byte, error) {
		if name == devpodExe && len(args) > 0 && args[0] == "list" {
			mu.Lock()
			isDeleted := deleted42
			mu.Unlock()
			if isDeleted {
				return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}}), nil
			}
			return formatDevpodWorkspaceList([]DevpodWorkspace{{ID: "synth"}, {ID: "synth-42"}}), nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "ps" {
			return []byte("synth|sh.loft.devpod.workspace.id=synth\nsynth-42|sh.loft.devpod.workspace.id=synth-42\n"), nil
		}
		if name == devpodExe && len(args) > 1 && args[0] == "delete" {
			mu.Lock()
			if args[1] == "synth-42" {
				deleted42 = true
			}
			mu.Unlock()
			env.mu.Lock()
			env.deletes = append(env.deletes, strings.Join(args, " "))
			env.mu.Unlock()
			return []byte("ok"), nil
		}
		return []byte("ok"), nil
	}
	commandRunnerWithEnv = func(extraEnv []string, name string, args ...string) ([]byte, error) {
		env.mu.Lock()
		env.wrappedUps = append(env.wrappedUps, strings.Join(args, " "))
		env.mu.Unlock()
		return []byte("ok"), nil
	}

	// Simulate fresh daemon cache on restart.
	globalCache = srvPkg.NewCache()
	cfg := &config{once: true, containerList: env.listFile, maxIssueContainers: 5}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("cycle 1 error: %v", err)
	}

	if freshMgr == nil || !freshMgr.IsActive("synth-42") || !freshMgr.IsHealthy("synth-42") {
		t.Fatalf("expected fresh manager to recognize synth-42 as active and healthy, got %+v", freshMgr.Active())
	}
	onCalls, offCalls := env.power.counts()
	if onCalls != 0 || offCalls != 0 {
		t.Errorf("expected no HA TurnOn/TurnOff on restart cycle 1, got on=%d off=%d", onCalls, offCalls)
	}
	env.mu.Lock()
	wraps := len(env.wrappedUps)
	lbl43 := append([]string(nil), env.addedLabels["brotherlogic/synth#43"]...)
	deletes1 := append([]string(nil), env.deletes...)
	env.mu.Unlock()
	if wraps != 0 {
		t.Errorf("expected second eurorack issue #43 NOT launched, got wrappedUps=%d", wraps)
	}
	if containsStr(lbl43, "container-failed") {
		t.Errorf("expected #43 untouched (no container-failed), got labels=%v", lbl43)
	}
	if hasSlicePrefix(deletes1, "synth-42") {
		t.Errorf("expected synth-42 preserved during cycle 1, got deletes=%v", deletes1)
	}

	// Cycle 2: close issue #42 and restart again with another fresh manager.
	closed := "closed"
	iss42.State = &closed
	globalCache = srvPkg.NewCache()
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("cycle 2 error: %v", err)
	}

	_, offCalls = env.power.counts()
	if offCalls != 1 {
		t.Errorf("expected TurnOff=1 when #42 closed after restart, got %d", offCalls)
	}
	env.mu.Lock()
	deletes2 := append([]string(nil), env.deletes...)
	env.mu.Unlock()
	if !hasSlicePrefix(deletes2, "synth-42") {
		t.Errorf("expected synth-42 deleted in cycle 2, got deletes=%v", deletes2)
	}
	if freshMgr.IsActive("synth-42") || freshMgr.Active() != nil {
		t.Errorf("expected fresh manager state cleared after teardown, got %+v", freshMgr.Active())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected %s removed after cycle 2 teardown, got err=%v", statePath, err)
	}
}

func TestEurorackServiceFileAndReadme(t *testing.T) {
	serviceBytes, err := os.ReadFile("service-file")
	if err != nil {
		t.Fatalf("failed to read service-file: %v", err)
	}
	serviceContent := string(serviceBytes)
	wantServiceLine := "EnvironmentFile=-%h/.config/devcontainer-manager/env"
	if !strings.Contains(serviceContent, wantServiceLine) {
		t.Errorf("service-file missing required line %q", wantServiceLine)
	}

	readmeBytes, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("failed to read README.md: %v", err)
	}
	readmeContent := string(readmeBytes)

	requiredReadmeSubstrings := []string{
		"-hass_url",
		"-hass_token",
		"-eurorack_switch_entity",
		"-eurorack_midi_device",
		"-eurorack_audio_device",
		"-eurorack_midi_timeout",
		"HASS_URL",
		"HASS_TOKEN",
		"EURORACK_SWITCH_ENTITY",
		"EURORACK_MIDI_DEVICE",
		"EURORACK_AUDIO_DEVICE",
		"eurorack-",
		"/dev/snd",
		"brotherlogic/eurorack",
		"eurorack_state.json",
		"~/.config/devcontainer-manager/env",
		"Eurorack Power-On Failed",
		"Eurorack Power-Off Failed",
	}
	for _, want := range requiredReadmeSubstrings {
		if !strings.Contains(readmeContent, want) {
			t.Errorf("README.md missing expected Eurorack documentation reference %q", want)
		}
	}
}

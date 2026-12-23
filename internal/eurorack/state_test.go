package eurorack

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLoadSaveClear(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "config", "eurorack_state.json")

	mgr := NewManager(statePath)

	// Load on non-existent file returns nil and leaves state empty.
	if err := mgr.Load(); err != nil {
		t.Fatalf("Load() on missing file returned error: %v", err)
	}
	if got := mgr.Active(); got != nil {
		t.Fatalf("Active() = %+v, want nil", got)
	}

	// Acquire persists initial state atomically with Healthy: false.
	if !mgr.TryAcquire("eurorack-42", "brotherlogic/eurorack", 42) {
		t.Fatalf("TryAcquire() returned false, want true")
	}

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("failed to read state file %s: %v", statePath, err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("state file is not valid JSON: %v", err)
	}
	if decoded["container_id"] != "eurorack-42" {
		t.Errorf("container_id = %v, want eurorack-42", decoded["container_id"])
	}
	if decoded["repo"] != "brotherlogic/eurorack" {
		t.Errorf("repo = %v, want brotherlogic/eurorack", decoded["repo"])
	}
	if decoded["issue_number"] != float64(42) {
		t.Errorf("issue_number = %v, want 42", decoded["issue_number"])
	}
	if decoded["healthy"] != false {
		t.Errorf("healthy = %v, want false", decoded["healthy"])
	}
	if startedStr, ok := decoded["started_at"].(string); !ok || startedStr == "" {
		t.Errorf("started_at = %v, want non-empty timestamp string", decoded["started_at"])
	}

	// Ensure no leftover temp files remain in the state directory.
	entries, err := os.ReadDir(filepath.Dir(statePath))
	if err != nil {
		t.Fatalf("ReadDir failed: %v", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Errorf("found leftover temp file: %s", entry.Name())
		}
	}

	// Active returns a defensive copy.
	activeCopy := mgr.Active()
	if activeCopy == nil {
		t.Fatalf("Active() = nil, want non-nil")
	}
	origID := activeCopy.ContainerID
	origStartedAt := activeCopy.StartedAt
	activeCopy.ContainerID = "mutated"
	activeCopy.Healthy = true
	if got := mgr.Active(); got == nil || got.ContainerID != origID || got.Healthy {
		t.Fatalf("mutating Active() copy modified internal state: %+v", got)
	}

	// Fresh manager loads exact persisted state.
	reloaded := NewManager(statePath)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded.Load() returned error: %v", err)
	}
	got := reloaded.Active()
	if got == nil {
		t.Fatalf("reloaded.Active() = nil, want non-nil")
	}
	if got.ContainerID != "eurorack-42" || got.Repo != "brotherlogic/eurorack" || got.IssueNumber != 42 || got.Healthy {
		t.Errorf("reloaded.Active() = %+v, unexpected fields", got)
	}
	if !got.StartedAt.Equal(origStartedAt) {
		t.Errorf("reloaded StartedAt = %v, want %v", got.StartedAt, origStartedAt)
	}

	// Explicit Save persists state cleanly.
	if err := reloaded.Save(); err != nil {
		t.Fatalf("reloaded.Save() returned error: %v", err)
	}

	// Clear resets memory state and removes file.
	if err := reloaded.Clear(); err != nil {
		t.Fatalf("Clear() returned error: %v", err)
	}
	if reloaded.Active() != nil {
		t.Errorf("Active() after Clear() = %+v, want nil", reloaded.Active())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file still exists after Clear(): err=%v", err)
	}

	// Second Clear on missing file is a no-op.
	if err := reloaded.Clear(); err != nil {
		t.Errorf("second Clear() returned error: %v", err)
	}

	// Load on corrupt JSON returns an error.
	if err := os.WriteFile(statePath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("failed to write corrupt JSON: %v", err)
	}
	if err := reloaded.Load(); err == nil {
		t.Errorf("Load() on corrupt JSON returned nil error, want non-nil")
	}
}

func TestTryAcquireConcurrentContention(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
	mgr := NewManager(statePath)

	// Empty container ID is rejected.
	if mgr.TryAcquire("", "brotherlogic/eurorack", 1) {
		t.Fatalf("TryAcquire with empty containerID returned true, want false")
	}

	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners []string

	for i := 1; i <= workers; i++ {
		wg.Add(1)
		id := fmt.Sprintf("repo-%d", i)
		go func(containerID string, issueNum int) {
			defer wg.Done()
			<-start
			if mgr.TryAcquire(containerID, "brotherlogic/repo", issueNum) {
				mu.Lock()
				winners = append(winners, containerID)
				mu.Unlock()
			}
		}(id, i)
	}

	close(start)
	wg.Wait()

	if len(winners) != 1 {
		t.Fatalf("expected exactly 1 winner, got %d: %v", len(winners), winners)
	}
	winner := winners[0]
	if !mgr.IsActive(winner) {
		t.Errorf("IsActive(%q) = false, want true", winner)
	}
	if mgr.IsHealthy(winner) {
		t.Errorf("IsHealthy(%q) = true, want false", winner)
	}

	reloaded := NewManager(statePath)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded.Load() failed: %v", err)
	}
	if !reloaded.IsActive(winner) {
		t.Errorf("persisted active container does not match winner %q: %+v", winner, reloaded.Active())
	}

	// Re-acquiring with the same containerID is idempotent and preserves Healthy and StartedAt.
	if err := mgr.MarkHealthy(winner); err != nil {
		t.Fatalf("MarkHealthy(%q) failed: %v", winner, err)
	}
	before := mgr.Active()
	if !mgr.TryAcquire(winner, "brotherlogic/other", 999) {
		t.Errorf("re-acquire by current holder %q returned false, want true", winner)
	}
	after := mgr.Active()
	if !after.Healthy {
		t.Errorf("re-acquire clobbered Healthy flag")
	}
	if !after.StartedAt.Equal(before.StartedAt) {
		t.Errorf("re-acquire clobbered StartedAt: got %v, want %v", after.StartedAt, before.StartedAt)
	}
	if after.Repo != before.Repo || after.IssueNumber != before.IssueNumber {
		t.Errorf("re-acquire clobbered metadata: got %+v, want %+v", after, before)
	}
}

func TestMarkHealthyAndReleaseFailedTransitions(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
	mgr := NewManager(statePath)

	// ReleaseFailed when nothing is active is an idempotent no-op.
	if err := mgr.ReleaseFailed("none"); err != nil {
		t.Fatalf("ReleaseFailed() on empty manager returned error: %v", err)
	}

	if !mgr.TryAcquire("repo-10", "brotherlogic/eurorack", 10) {
		t.Fatalf("TryAcquire(repo-10) returned false")
	}
	if !mgr.IsActive("repo-10") || mgr.IsHealthy("repo-10") {
		t.Fatalf("unexpected initial state: active=%v healthy=%v", mgr.IsActive("repo-10"), mgr.IsHealthy("repo-10"))
	}

	// Mismatched containerID must error and leave state unchanged.
	if err := mgr.MarkHealthy("other"); err == nil {
		t.Errorf("MarkHealthy(other) returned nil error, want error")
	}
	if mgr.IsHealthy("repo-10") {
		t.Errorf("repo-10 became healthy after mismatched MarkHealthy")
	}

	// MarkHealthy succeeds and persists healthy=true.
	if err := mgr.MarkHealthy("repo-10"); err != nil {
		t.Fatalf("MarkHealthy(repo-10) returned error: %v", err)
	}
	if !mgr.IsHealthy("repo-10") {
		t.Errorf("IsHealthy(repo-10) = false, want true")
	}

	reloaded := NewManager(statePath)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reloaded.Load() returned error: %v", err)
	}
	if !reloaded.IsHealthy("repo-10") {
		t.Errorf("reloaded.IsHealthy(repo-10) = false, want true")
	}

	// Mismatched ReleaseFailed must error and preserve active healthy state.
	if err := mgr.ReleaseFailed("other"); err == nil {
		t.Errorf("ReleaseFailed(other) returned nil error, want error")
	}
	if !mgr.IsActive("repo-10") || !mgr.IsHealthy("repo-10") {
		t.Errorf("mismatched ReleaseFailed modified active state: %+v", mgr.Active())
	}

	// Clear and test ReleaseFailed from initial unhealthy state.
	if err := mgr.Clear(); err != nil {
		t.Fatalf("Clear() returned error: %v", err)
	}
	if !mgr.TryAcquire("repo-11", "brotherlogic/eurorack", 11) {
		t.Fatalf("TryAcquire(repo-11) returned false")
	}
	if err := mgr.ReleaseFailed("repo-11"); err != nil {
		t.Fatalf("ReleaseFailed(repo-11) returned error: %v", err)
	}
	if mgr.Active() != nil {
		t.Errorf("Active() after ReleaseFailed = %+v, want nil", mgr.Active())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("state file still exists after ReleaseFailed: err=%v", err)
	}
	if !mgr.TryAcquire("repo-12", "brotherlogic/eurorack", 12) {
		t.Errorf("TryAcquire(repo-12) after ReleaseFailed returned false, want true")
	}
}

func TestReconcileRetainsActiveContainer(t *testing.T) {
	for _, healthy := range []bool{true, false} {
		name := "unhealthy"
		if healthy {
			name = "healthy"
		}
		t.Run(name, func(t *testing.T) {
			statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
			seed := NewManager(statePath)
			if !seed.TryAcquire("eurorack-77", "brotherlogic/eurorack", 77) {
				t.Fatalf("seed TryAcquire failed")
			}
			if healthy {
				if err := seed.MarkHealthy("eurorack-77"); err != nil {
					t.Fatalf("seed MarkHealthy failed: %v", err)
				}
			}
			want := seed.Active()

			// Fresh manager calling Reconcile directly (without calling Load first).
			mgr := NewManager(statePath)
			lookupCalled := false
			err := mgr.Reconcile(
				map[string]bool{"eurorack-77": true},
				[]WorkspaceInfo{
					{ID: "eurorack-77", Repo: "brotherlogic/eurorack", IssueNumber: 77},
					{ID: "eurorack-88", Repo: "brotherlogic/eurorack", IssueNumber: 88},
				},
				func(repo string, issueNum int) (bool, bool, bool, error) {
					lookupCalled = true
					return true, true, true, nil
				},
			)
			if err != nil {
				t.Fatalf("Reconcile returned error: %v", err)
			}
			if lookupCalled {
				t.Errorf("issueLookup should not be called when persisted active container is still live")
			}
			got := mgr.Active()
			if got == nil {
				t.Fatalf("Active() = nil, want %+v", want)
			}
			if got.ContainerID != want.ContainerID || got.Healthy != want.Healthy || !got.StartedAt.Equal(want.StartedAt) {
				t.Errorf("Active() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestReconcileAdoptsUnrecognizedLiveContainer(t *testing.T) {
	t.Run("via running map", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
		mgr := NewManager(statePath)

		workspaces := []WorkspaceInfo{
			{ID: "base-repo", Repo: "brotherlogic/eurorack", IssueNumber: 0},
			{ID: "lookup-err-1", Repo: "brotherlogic/other", IssueNumber: 1},
			{ID: "closed-2", Repo: "brotherlogic/eurorack", IssueNumber: 2},
			{ID: "non-eurorack-3", Repo: "brotherlogic/repo", IssueNumber: 3},
			{ID: "stopped-not-ready-4", Repo: "brotherlogic/eurorack", IssueNumber: 4},
			{ID: "live-eurorack-5", Repo: "brotherlogic/eurorack", IssueNumber: 5},
		}
		running := map[string]bool{
			"live-eurorack-5": true,
		}

		err := mgr.Reconcile(running, workspaces, func(repo string, issueNum int) (bool, bool, bool, error) {
			switch issueNum {
			case 1:
				return false, false, false, errors.New("transient github error")
			case 2:
				return false, true, true, nil
			case 3:
				return true, false, true, nil
			case 4:
				return true, true, false, nil
			case 5:
				return true, true, false, nil
			default:
				t.Fatalf("unexpected issue lookup: %s#%d", repo, issueNum)
				return false, false, false, nil
			}
		})
		if err != nil {
			t.Fatalf("Reconcile returned error despite valid adoption candidate: %v", err)
		}
		if !mgr.IsActive("live-eurorack-5") || !mgr.IsHealthy("live-eurorack-5") {
			t.Fatalf("expected live-eurorack-5 adopted as healthy, got: %+v", mgr.Active())
		}

		reloaded := NewManager(statePath)
		if err := reloaded.Load(); err != nil {
			t.Fatalf("reloaded.Load() returned error: %v", err)
		}
		if !reloaded.IsActive("live-eurorack-5") || !reloaded.IsHealthy("live-eurorack-5") {
			t.Fatalf("adopted state not persisted: %+v", reloaded.Active())
		}
	})

	t.Run("via container-ready label", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
		mgr := NewManager(statePath)

		err := mgr.Reconcile(
			map[string]bool{},
			[]WorkspaceInfo{{ID: "ready-eurorack-9", Repo: "brotherlogic/eurorack", IssueNumber: 9}},
			func(repo string, issueNum int) (bool, bool, bool, error) {
				return true, true, true, nil
			},
		)
		if err != nil {
			t.Fatalf("Reconcile returned error: %v", err)
		}
		if !mgr.IsActive("ready-eurorack-9") || !mgr.IsHealthy("ready-eurorack-9") {
			t.Fatalf("expected ready-eurorack-9 adopted as healthy, got: %+v", mgr.Active())
		}
	})

	t.Run("returns lookup error when nothing adopted", func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
		mgr := NewManager(statePath)

		wantErr := errors.New("api down")
		err := mgr.Reconcile(
			map[string]bool{"eurorack-1": true},
			[]WorkspaceInfo{{ID: "eurorack-1", Repo: "brotherlogic/eurorack", IssueNumber: 1}},
			func(repo string, issueNum int) (bool, bool, bool, error) {
				return false, false, false, wantErr
			},
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("Reconcile error = %v, want %v", err, wantErr)
		}
		if mgr.Active() != nil {
			t.Fatalf("Active() = %+v, want nil", mgr.Active())
		}
	})
}

func TestReconcileClearsStaleState(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "eurorack_state.json")
	seed := NewManager(statePath)
	if !seed.TryAcquire("deleted-eurorack-100", "brotherlogic/eurorack", 100) {
		t.Fatalf("seed TryAcquire failed")
	}
	if err := seed.MarkHealthy("deleted-eurorack-100"); err != nil {
		t.Fatalf("seed MarkHealthy failed: %v", err)
	}

	mgr := NewManager(statePath)
	if err := mgr.Load(); err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	err := mgr.Reconcile(
		map[string]bool{"other-container": true},
		[]WorkspaceInfo{{ID: "other-container", Repo: "brotherlogic/other", IssueNumber: 5}},
		func(repo string, issueNum int) (bool, bool, bool, error) {
			return true, false, true, nil
		},
	)
	if err != nil {
		t.Fatalf("Reconcile returned error: %v", err)
	}
	if mgr.Active() != nil {
		t.Fatalf("stale Active() was not cleared: %+v", mgr.Active())
	}
	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale state file was not removed: err=%v", err)
	}
	if !mgr.TryAcquire("eurorack-101", "brotherlogic/eurorack", 101) {
		t.Errorf("TryAcquire after stale state clear returned false, want true")
	}
}

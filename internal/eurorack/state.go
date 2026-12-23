package eurorack

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ActiveState captures the currently active exclusive Eurorack issue container.
type ActiveState struct {
	ContainerID string    `json:"container_id"`
	Repo        string    `json:"repo"`
	IssueNumber int       `json:"issue_number"`
	Healthy     bool      `json:"healthy"`
	StartedAt   time.Time `json:"started_at"`
}

// WorkspaceInfo carries active workspace metadata without coupling this package to main.
type WorkspaceInfo struct {
	ID          string
	Repo        string
	IssueNumber int
}

// Manager coordinates exclusive access to the single Eurorack hardware slot
// and persists active state to disk using atomic writes.
type Manager struct {
	mu        sync.Mutex
	statePath string
	active    *ActiveState
}

// NewManager creates a state Manager backed by statePath.
func NewManager(statePath string) *Manager {
	return &Manager{statePath: statePath}
}

// Load reads persisted active state from disk into memory.
func (m *Manager) Load() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loadLocked()
}

func (m *Manager) loadLocked() error {
	if m.statePath == "" {
		m.active = nil
		return nil
	}

	data, err := os.ReadFile(m.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.active = nil
			return nil
		}
		return err
	}

	var state ActiveState
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.ContainerID == "" {
		m.active = nil
		return nil
	}

	m.active = &state
	return nil
}

// Save atomically persists the current active state to disk.
func (m *Manager) Save() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.saveLocked()
}

func (m *Manager) saveLocked() error {
	if m.statePath == "" {
		return nil
	}
	if m.active == nil {
		if err := os.Remove(m.statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}

	dir := filepath.Dir(m.statePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(m.active, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmpFile, err := os.CreateTemp(dir, ".eurorack_state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpPath, m.statePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Clear resets in-memory active state and removes the persisted state file.
func (m *Manager) Clear() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clearLocked()
}

func (m *Manager) clearLocked() error {
	m.active = nil
	if m.statePath == "" {
		return nil
	}
	if err := os.Remove(m.statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// TryAcquire atomically claims the single concurrent Eurorack slot if unoccupied
// or already held by containerID, persisting initial state with Healthy: false.
func (m *Manager) TryAcquire(containerID, repo string, issueNum int) bool {
	if containerID == "" {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active != nil {
		return m.active.ContainerID == containerID
	}

	m.active = &ActiveState{
		ContainerID: containerID,
		Repo:        repo,
		IssueNumber: issueNum,
		Healthy:     false,
		StartedAt:   time.Now().UTC(),
	}
	if err := m.saveLocked(); err != nil {
		m.active = nil
		return false
	}
	return true
}

// MarkHealthy marks the active container as healthy and persists the update.
func (m *Manager) MarkHealthy(containerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if containerID == "" || m.active == nil || m.active.ContainerID != containerID {
		return fmt.Errorf("container %q does not hold the active eurorack slot", containerID)
	}

	prev := m.active.Healthy
	m.active.Healthy = true
	if err := m.saveLocked(); err != nil {
		m.active.Healthy = prev
		return err
	}
	return nil
}

// ReleaseFailed releases the active slot and clears persisted state without marking healthy.
func (m *Manager) ReleaseFailed(containerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active == nil {
		return m.clearLocked()
	}
	if m.active.ContainerID != containerID {
		return fmt.Errorf("container %q does not hold the active eurorack slot", containerID)
	}
	return m.clearLocked()
}

// IsActive reports whether containerID currently holds the active Eurorack slot.
func (m *Manager) IsActive(containerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return containerID != "" && m.active != nil && m.active.ContainerID == containerID
}

// IsHealthy reports whether containerID is active and marked healthy.
func (m *Manager) IsHealthy(containerID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return containerID != "" && m.active != nil && m.active.ContainerID == containerID && m.active.Healthy
}

// Active returns a copy of the current active state, or nil if no container holds the slot.
func (m *Manager) Active() *ActiveState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		return nil
	}
	cp := *m.active
	return &cp
}

// Reconcile synchronizes persisted state against live workspaces/running containers
// and open issues so daemon restarts retain active state, adopt unrecognized live
// Eurorack containers, or clear stale state for deleted containers.
func (m *Manager) Reconcile(
	running map[string]bool,
	workspaces []WorkspaceInfo,
	issueLookup func(repo string, issueNum int) (open bool, hasEurorackLabel bool, hasContainerReady bool, err error),
) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.active == nil {
		if err := m.loadLocked(); err != nil {
			return err
		}
	}

	workspaceExists := make(map[string]bool, len(workspaces))
	for _, ws := range workspaces {
		if ws.ID != "" {
			workspaceExists[ws.ID] = true
		}
	}

	if m.active != nil {
		if workspaceExists[m.active.ContainerID] || running[m.active.ContainerID] {
			return nil
		}
		if err := m.clearLocked(); err != nil {
			return err
		}
	}

	if issueLookup == nil {
		return nil
	}

	var firstErr error
	for _, ws := range workspaces {
		if ws.ID == "" || ws.Repo == "" || ws.IssueNumber <= 0 {
			continue
		}
		open, hasEurorackLabel, hasContainerReady, err := issueLookup(ws.Repo, ws.IssueNumber)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if open && hasEurorackLabel && (hasContainerReady || running[ws.ID]) {
			m.active = &ActiveState{
				ContainerID: ws.ID,
				Repo:        ws.Repo,
				IssueNumber: ws.IssueNumber,
				Healthy:     true,
				StartedAt:   time.Now().UTC(),
			}
			if err := m.saveLocked(); err != nil {
				m.active = nil
				return err
			}
			return nil
		}
	}

	return firstErr
}

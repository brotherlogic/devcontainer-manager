package main

// Trigger PR review for assign reviewer
// Trigger PR review for issue closer

import (
	"context"
	"errors"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/brotherlogic/devcontainer-manager/internal/eurorack"
	"github.com/brotherlogic/devcontainer-manager/proto"
	"github.com/brotherlogic/devcontainer-manager/server"
	"github.com/google/go-github/v50/github"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	pb "google.golang.org/protobuf/proto"
)

func getGHClient() (*github.Client, error) {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		// Try to get token from gh cli
		cmd := exec.Command("gh", "auth", "token")
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("failed to get token from gh cli: %w", err)
		}
		token = strings.TrimSpace(string(out))
	}

	if token == "" {
		return nil, fmt.Errorf("GITHUB_TOKEN is not set")
	}

	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: token},
	)
	tc := oauth2.NewClient(context.Background(), ts)

	return github.NewClient(tc), nil
}

var devpodExe = "devpod"

// devpodMutex serializes all DevPod CLI operations across goroutines to prevent read/write race conditions on ~/.devpod/config.yaml.
var devpodMutex sync.Mutex

func isDevpodCommand(name string) bool {
	return name == devpodExe || name == "devpod" || name == "devpod-cli"
}

// runDevpodCommand executes commandRunner with mutex locking when calling devpod CLI commands.
func runDevpodCommand(name string, args ...string) ([]byte, error) {
	if isDevpodCommand(name) {
		devpodMutex.Lock()
		defer devpodMutex.Unlock()
	}
	return commandRunner(name, args...)
}

// runDevpodCommandWithEnv executes commandRunnerWithEnv with mutex locking when calling devpod CLI commands.
func runDevpodCommandWithEnv(extraEnv []string, name string, args ...string) ([]byte, error) {
	if isDevpodCommand(name) {
		devpodMutex.Lock()
		defer devpodMutex.Unlock()
	}
	return commandRunnerWithEnv(extraEnv, name, args...)
}

func mergeEnv(baseEnv, extraEnv []string) []string {
	merged := make([]string, 0, len(baseEnv)+len(extraEnv))
	indexByKey := make(map[string]int, len(baseEnv)+len(extraEnv))
	add := func(entry string) {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			merged = append(merged, entry)
			return
		}
		key := entry[:eq]
		if idx, exists := indexByKey[key]; exists {
			merged[idx] = entry
		} else {
			indexByKey[key] = len(merged)
			merged = append(merged, entry)
		}
	}
	for _, entry := range baseEnv {
		add(entry)
	}
	for _, entry := range extraEnv {
		add(entry)
	}
	return merged
}

func defaultCommandRunnerWithEnv(extraEnv []string, name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = mergeEnv(os.Environ(), extraEnv)
	return cmd.CombinedOutput()
}

func init() {
	if _, err := exec.LookPath("devpod-cli"); err == nil {
		devpodExe = "devpod-cli"
	}
}

var commandRunner = func(name string, args ...string) ([]byte, error) {
	cmd := exec.Command(name, args...)
	return cmd.CombinedOutput()
}

var commandRunnerWithEnv = defaultCommandRunnerWithEnv

var (
	eurorackPowerControllerProvider = func(cfg *config) eurorack.PowerController {
		return eurorack.NewHASSClient(eurorack.HASSConfig{
			BaseURL:  cfg.hassURL,
			Token:    cfg.hassToken,
			EntityID: cfg.eurorackSwitchEntity,
		})
	}
	eurorackHardwareProbeProvider = func(cfg *config) eurorack.HardwareProbe {
		return &eurorack.ALSAProbe{
			MIDIDeviceFilter:  cfg.eurorackMIDIDevice,
			AudioDeviceFilter: cfg.eurorackAudioDevice,
			Timeout:           cfg.eurorackMIDITimeout,
		}
	}
	eurorackManagerProvider = func() *eurorack.Manager {
		return eurorack.NewManager(filepath.Join(getConfigDir(), "eurorack_state.json"))
	}
	eurorackResolveAudioGIDProvider = eurorack.ResolveAudioGID
	eurorackLookPathProvider        = exec.LookPath
	eurorackPrepareWrapperProvider  = eurorack.PrepareDockerWrapper
)

func markCacheContainerEurorack(containerID string) {
	if containerID == "" {
		return
	}
	existing, ok := globalCache.Get(containerID)
	if !ok || existing == nil {
		return
	}
	if existing.GetIsEurorack() {
		return
	}
	cp := pb.Clone(existing).(*proto.DevcontainerConfig)
	cp.IsEurorack = true
	globalCache.Update(containerID, cp)
}

func prepareEurorackDevpodEnv() ([]string, func(), error) {
	audioGID, err := eurorackResolveAudioGIDProvider()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve host audio GID: %w", err)
	}
	realDockerPath, err := eurorackLookPathProvider("docker")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to locate docker executable: %w", err)
	}
	wrapperDir, cleanup, err := eurorackPrepareWrapperProvider(realDockerPath, audioGID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to prepare docker wrapper: %w", err)
	}
	newPath := wrapperDir
	if curPath := os.Getenv("PATH"); curPath != "" {
		newPath = wrapperDir + string(os.PathListSeparator) + curPath
	}
	return []string{"PATH=" + newPath}, cleanup, nil
}

func runEurorackDevpodUp(repo, repoURL, containerID string) ([]byte, error) {
	extraEnv, cleanup, err := prepareEurorackDevpodEnv()
	if err != nil {
		return nil, err
	}
	defer cleanup()
	return runCommandWithLogEnv(repo, extraEnv, devpodExe, "up", repoURL, "--id", containerID, "--ide", "none", "--recreate")
}

type DevpodWorkspace struct {
	ID     string `json:"id"`
	UID    string `json:"uid"`
	Source struct {
		GitRepository string `json:"gitRepository"`
		LocalFolder   string `json:"localFolder"`
	} `json:"source"`
}

type devpodWorkspace = DevpodWorkspace

func findPeerIssueContainers(workspaces []DevpodWorkspace, targetID string, projectID string) []string {
	return findPeerIssueContainersExcluding(workspaces, targetID, projectID, nil)
}

func findPeerIssueContainersExcluding(workspaces []DevpodWorkspace, targetID string, projectID string, exclude map[string]bool) []string {
	var peers []string
	prefix := projectID + "-"
	for _, w := range workspaces {
		if w.ID == targetID || exclude[w.ID] {
			continue
		}
		if strings.HasPrefix(w.ID, prefix) {
			rem := w.ID[len(prefix):]
			if rem == "" {
				continue
			}
			isNumeric := true
			for _, r := range rem {
				if r < '0' || r > '9' {
					isNumeric = false
					break
				}
			}
			if isNumeric {
				peers = append(peers, w.ID)
			}
		}
	}
	return peers
}

func teardownContainer(
	ctx context.Context,
	repo string,
	containerID string,
	workspaces []DevpodWorkspace,
	excludePeers map[string]bool,
	projectRepoMap map[string]string,
	running map[string]bool,
	stateMu *sync.Mutex,
	trackedSHAs map[string]string,
	wg *sync.WaitGroup,
	reason string,
) bool {
	if projectID, issueNumber, ok := parsePeerID(containerID); ok {
		if projectRepo, exists := projectRepoMap[projectID]; exists && projectRepo != "" {
			peers := findPeerIssueContainersExcluding(workspaces, containerID, projectID, excludePeers)
			if len(peers) > 0 {
				runningCopy := make(map[string]bool)
				stateMu.Lock()
				for k, v := range running {
					runningCopy[k] = v
				}
				stateMu.Unlock()
				wg.Add(1)
				go func(r string, p []string, iNum int) {
					defer wg.Done()
					notifyPeerContainers(ctx, r, p, runningCopy, iNum)
				}(projectRepo, peers, issueNumber)
			}
		}
	}

	extractAndReportTokenUsage(repo, containerID)
	if errStop := stopContainer(repo, containerID); errStop != nil {
		logWithPrefix(repo, "Warning: failed to stop container %s during %s: %v", containerID, reason, errStop)
	}
	if errDelete := deleteContainerOnly(repo, containerID); errDelete != nil {
		logWithPrefix(repo, "Warning: failed to delete container %s during %s: %v", containerID, reason, errDelete)
		return false
	}
	if _, exists := getTrackedSHA(containerID, trackedSHAs); exists {
		deleteTrackedSHA(containerID, trackedSHAs)
		return true
	}
	return false
}

func teardownWithEurorackPowerOff(
	ctx context.Context,
	client *github.Client,
	eurorackManager *eurorack.Manager,
	powerCtrl eurorack.PowerController,
	repo string,
	containerID string,
	workspaces []DevpodWorkspace,
	excludePeers map[string]bool,
	projectRepoMap map[string]string,
	running map[string]bool,
	stateMu *sync.Mutex,
	trackedSHAs map[string]string,
	wg *sync.WaitGroup,
	reason string,
) bool {
	wasActive := eurorackManager != nil && eurorackManager.IsActive(containerID)
	wasHealthy := eurorackManager != nil && eurorackManager.IsHealthy(containerID)

	if wasHealthy {
		var triggerOwner, triggerRepo string
		var triggerIssueNum int
		if active := eurorackManager.Active(); active != nil {
			if o, r, err := parseOwnerRepo(active.Repo); err == nil {
				triggerOwner, triggerRepo = o, r
			}
			triggerIssueNum = active.IssueNumber
		}
		if triggerOwner == "" || triggerRepo == "" {
			if o, r, err := parseOwnerRepo(repo); err == nil {
				triggerOwner, triggerRepo = o, r
			}
		}
		if triggerIssueNum == 0 {
			if _, iNum, ok := parsePeerID(containerID); ok {
				triggerIssueNum = iNum
			}
		}

		var turnOffErr error
		if powerCtrl == nil {
			turnOffErr = errors.New("eurorack power controller is nil")
		} else {
			turnOffErr = powerCtrl.TurnOff(ctx)
		}
		if turnOffErr != nil {
			logWithPrefix(repo, "Warning: failed to power off Eurorack during %s of %s (rack may still be powered on); continuing container teardown: %v", reason, containerID, turnOffErr)
			if client != nil {
				details := fmt.Sprintf("Stage: Home Assistant switch/turn_off during %s of container %s. Warning: the physical Eurorack may still be powered on.", reason, containerID)
				wg.Add(1)
				go func(o, r string, iNum int, e error, d string) {
					defer wg.Done()
					reportEurorackFailure(ctx, client, eurorackPowerOffFailedTitle, o, r, iNum, e, d)
				}(triggerOwner, triggerRepo, triggerIssueNum, turnOffErr, details)
			}
		}
	} else if wasActive {
		logWithPrefix(repo, "Skipping Eurorack power-off during %s of unhealthy container %s (prior startup failure)", reason, containerID)
	}

	shaChanged := teardownContainer(ctx, repo, containerID, workspaces, excludePeers, projectRepoMap, running, stateMu, trackedSHAs, wg, reason)

	if wasActive && eurorackManager != nil {
		if clearErr := eurorackManager.Clear(); clearErr != nil {
			logWithPrefix(repo, "Warning: failed to clear Eurorack active state for %s after %s: %v", containerID, reason, clearErr)
		}
	}

	return shaChanged
}

// parsePeerID extracts the base workspace prefix and issue number from a peer container ID formatted as <baseID>-<issueNum>.
func parsePeerID(peerID string) (string, int, bool) {
	lastIdx := strings.LastIndex(peerID, "-")
	if lastIdx == -1 {
		return "", 0, false
	}
	issueNum, err := strconv.Atoi(peerID[lastIdx+1:])
	if err != nil || issueNum <= 0 {
		return "", 0, false
	}
	return peerID[:lastIdx], issueNum, true
}

func findPeerTmuxSession(repo, peerID string) (string, error) {
	sessionName := peerID
	out, err := runCommandWithLog(repo, devpodExe, "ssh", peerID, "--command", fmt.Sprintf("tmux has-session -t %s", shellQuote(peerID)))
	if err != nil {
		if baseID, _, ok := parsePeerID(peerID); ok {
			_, fallbackErr := runCommandWithLog(repo, devpodExe, "ssh", peerID, "--command", fmt.Sprintf("tmux has-session -t %s", shellQuote(baseID)))
			if fallbackErr == nil {
				return baseID, nil
			}
		}
		return "", fmt.Errorf("tmux session check failed: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return sessionName, nil
}

func pollPeerTmuxSession(ctx context.Context, repo, peerID string) (string, error) {
	ticker := time.NewTicker(pollingInterval)
	defer ticker.Stop()

	timeout := time.After(pollingTimeout)

	if sessionName, err := findPeerTmuxSession(repo, peerID); err == nil {
		return sessionName, nil
	}

	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timeout:
			return "", fmt.Errorf("timeout waiting for tmux session on peer %s", peerID)
		case <-ticker.C:
			if sessionName, err := findPeerTmuxSession(repo, peerID); err == nil {
				return sessionName, nil
			}
		}
	}
}

func ensureContainerAsleepLabel(ctx context.Context, repo, peerID string) {
	owner, repoName, err := parseOwnerRepo(repo)
	if err != nil {
		logWithPrefix(repo, "Warning: failed to parse owner/repo from %s for asleep peer %s: %v", repo, peerID, err)
		return
	}
	_, peerIssueNum, ok := parsePeerID(peerID)
	if !ok {
		logWithPrefix(repo, "Warning: failed to parse issue number from peer ID %s to retain container-asleep label", peerID)
		return
	}
	client, err := gitHubClientProvider()
	if err != nil || client == nil {
		logWithPrefix(repo, "Warning: failed to get GitHub client to retain container-asleep label for issue %d: %v", peerIssueNum, err)
		return
	}
	adjustIssueLabels(ctx, client, owner, repoName, peerIssueNum, "container-asleep", []string{"container-creating", "container-ready", "container-failed"}, "retaining container-asleep label after peer notification")
}

// retryWithBackoff runs fn up to maxAttempts times with exponential backoff, aborting early if ctx is cancelled.
func retryWithBackoff(ctx context.Context, maxAttempts int, initialBackoff, maxBackoff time.Duration, fn func(attempt int) error) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	backoff := initialBackoff
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = fn(attempt)
		if lastErr == nil {
			return nil
		}
		if attempt == maxAttempts {
			break
		}
		if backoff > 0 {
			timer := time.NewTimer(backoff)
			if ctx != nil {
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			} else {
				<-timer.C
			}
			backoff *= 2
			if maxBackoff > 0 && backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
	return lastErr
}

// sendPeerTmuxNotification injects prompt into the peer's tmux session, retrying transient SSH/tmux failures with backoff.
func sendPeerTmuxNotification(ctx context.Context, repo, peerID, sessionName, prompt string) ([]byte, error) {
	var lastOut []byte
	cmd := fmt.Sprintf("tmux send-keys -t %s %s C-m", sessionName, shellQuote(prompt))
	err := retryWithBackoff(ctx, peerNotifyMaxAttempts, peerNotifyInitialBackoff, peerNotifyMaxBackoff, func(_ int) error {
		out, cmdErr := runCommandWithLog(repo, devpodExe, "ssh", peerID, "--command", cmd)
		lastOut = out
		return cmdErr
	})
	return lastOut, err
}

func notifyPeerContainers(ctx context.Context, repo string, peers []string, running map[string]bool, issueNum int) {
	prompt := fmt.Sprintf("Issue #%d has been updated, please refresh", issueNum)
	for _, peerID := range peers {
		if ctx.Err() != nil {
			logWithPrefix(repo, "Context cancelled while notifying peer containers")
			return
		}

		if !running[peerID] {
			wakeOut, wakeErr := runCommandWithLog(repo, devpodExe, "up", peerID, "--ide", "none")
			if wakeErr != nil {
				logWithPrefix(repo, "Warning: failed to wake asleep peer container %s: %v (output: %s)", peerID, wakeErr, strings.TrimSpace(string(wakeOut)))
				ensureContainerAsleepLabel(ctx, repo, peerID)
				continue
			}

			sessionName, pollErr := pollPeerTmuxSession(ctx, repo, peerID)
			if pollErr != nil {
				logWithPrefix(repo, "Warning: failed to find tmux session for asleep peer %s within timeout: %v", peerID, pollErr)
			} else {
				injectOut, injectErr := sendPeerTmuxNotification(ctx, repo, peerID, sessionName, prompt)
				if injectErr != nil {
					logWithPrefix(repo, "Warning: failed to inject update notification into asleep peer %s after %d attempts: %v (output: %s)", peerID, peerNotifyMaxAttempts, injectErr, strings.TrimSpace(string(injectOut)))
				} else {
					logWithPrefix(repo, "Successfully notified asleep peer container %s of updated issue #%d", peerID, issueNum)
				}
			}

			if stopErr := stopContainer(repo, peerID); stopErr != nil {
				logWithPrefix(repo, "Warning: failed to re-stop asleep peer container %s: %v", peerID, stopErr)
			}
			ensureContainerAsleepLabel(ctx, repo, peerID)
			continue
		}

		var sessionName string
		err := retryWithBackoff(ctx, peerNotifyMaxAttempts, peerNotifyInitialBackoff, peerNotifyMaxBackoff, func(_ int) error {
			var findErr error
			sessionName, findErr = findPeerTmuxSession(repo, peerID)
			return findErr
		})
		if err != nil {
			if ctx.Err() != nil {
				logWithPrefix(repo, "Context cancelled while finding tmux session for active peer %s", peerID)
				return
			}
			logWithPrefix(repo, "Warning: failed to find tmux session for active peer %s after %d attempts: %v", peerID, peerNotifyMaxAttempts, err)
			continue
		}

		injectOut, injectErr := sendPeerTmuxNotification(ctx, repo, peerID, sessionName, prompt)
		if injectErr != nil {
			if ctx.Err() != nil {
				logWithPrefix(repo, "Context cancelled while injecting update notification into peer %s", peerID)
				return
			}
			logWithPrefix(repo, "Warning: failed to inject update notification into peer %s after %d attempts: %v (output: %s)", peerID, peerNotifyMaxAttempts, injectErr, strings.TrimSpace(string(injectOut)))
			continue
		}
		logWithPrefix(repo, "Successfully notified peer container %s of updated issue #%d", peerID, issueNum)
	}
}

func listDevpodWorkspaces() ([]DevpodWorkspace, error) {
	out, err := runDevpodCommand(devpodExe, "list", "--output", "json")
	if err != nil {
		return nil, err
	}

	outStr := string(out)
	// Strip ANSI escape codes
	re := regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	outStr = re.ReplaceAllString(outStr, "")

	var workspaces []DevpodWorkspace
	if err := json.Unmarshal([]byte(outStr), &workspaces); err != nil {
		lines := strings.Split(outStr, "\n")
		var found bool
		for i, line := range lines {
			if strings.HasPrefix(strings.TrimSpace(line), "[") {
				if err2 := json.Unmarshal([]byte(strings.Join(lines[i:], "\n")), &workspaces); err2 == nil {
					found = true
					break
				}
			}
		}
		if !found {
			start := strings.Index(outStr, "[")
			end := strings.LastIndex(outStr, "]")
			if start != -1 && end != -1 && end >= start {
				if err3 := json.Unmarshal([]byte(outStr[start:end+1]), &workspaces); err3 == nil {
					found = true
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("failed to parse devpod list json: %w", err)
		}
	}
	return workspaces, nil
}

type DockerContainer struct {
	Names  string
	Labels string
}

var listRunningDockerContainers = func() ([]DockerContainer, error) {
	out, err := commandRunner("docker", "ps", "--format", "{{.Names}}|{{.Labels}}")
	if err != nil {
		return nil, fmt.Errorf("failed to run docker ps: %w", err)
	}

	var containers []DockerContainer
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		name := parts[0]
		labels := ""
		if len(parts) > 1 {
			labels = parts[1]
		}
		containers = append(containers, DockerContainer{
			Names:  name,
			Labels: labels,
		})
	}
	return containers, nil
}

func isWorkspaceRunningInDocker(w DevpodWorkspace, dockerContainers []DockerContainer) bool {
	for _, dc := range dockerContainers {
		// Check by name
		names := strings.Split(dc.Names, ",")
		for _, name := range names {
			name = strings.TrimSpace(strings.TrimPrefix(name, "/"))
			if name == w.ID {
				return true
			}
			if w.UID != "" && name == w.UID {
				return true
			}
		}

		// Check by labels
		labels := strings.Split(dc.Labels, ",")
		for _, label := range labels {
			label = strings.TrimSpace(label)
			parts := strings.SplitN(label, "=", 2)
			if len(parts) == 2 {
				key, val := parts[0], parts[1]
				if (key == "sh.loft.devpod.workspace.id" || key == "devpod.workspace.id" || key == "dev.containers.id") &&
					(val == w.ID || (w.UID != "" && val == w.UID)) {
					return true
				}
			}
		}
	}
	return false
}



var gitHubClientProvider = getGHClient

const (
	defaultIssueFetchLimit = "300"
	defaultIssueAPIPerPage = 100
)

func listOpenIssuesWithFilter(ctx context.Context, client *github.Client, owner, repoName string, assignedOnly bool) ([]*github.Issue, error) {
	repoPath := fmt.Sprintf("%s/%s", owner, repoName)
	args := []string{"issue", "list", "-R", repoPath, "--state", "open"}
	if assignedOnly {
		args = append(args, "--assignee", "*")
	}
	args = append(args, "--limit", defaultIssueFetchLimit, "--json", "number,title,labels,assignees,body")

	out, err := commandRunner("gh", args...)
	if err == nil {
		var rawIssues []struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
			Assignees []struct {
				Login string `json:"login"`
			} `json:"assignees"`
		}
		if errUnmarshal := json.Unmarshal(out, &rawIssues); errUnmarshal == nil {
			var issues []*github.Issue
			for _, raw := range rawIssues {
				num := raw.Number
				title := raw.Title
				body := raw.Body
				var labels []*github.Label
				for _, lbl := range raw.Labels {
					name := lbl.Name
					labels = append(labels, &github.Label{
						Name: &name,
					})
				}
				var assignees []*github.User
				for _, a := range raw.Assignees {
					login := a.Login
					assignees = append(assignees, &github.User{
						Login: &login,
					})
				}
				var assignee *github.User
				if len(assignees) > 0 {
					assignee = assignees[0]
				}
				issues = append(issues, &github.Issue{
					Number:    &num,
					Title:     &title,
					Body:      &body,
					Labels:    labels,
					Assignee:  assignee,
					Assignees: assignees,
				})
			}
			return issues, nil
		} else {
			err = errUnmarshal
			log.Printf("Warning: failed to parse JSON from gh issue list for %s: %v. Raw output: %s", repoPath, errUnmarshal, string(out))
		}
	} else {
		log.Printf("Warning: gh issue list command failed for %s: %v. Output: %s", repoPath, err, string(out))
	}

	if client != nil {
		log.Printf("Falling back to GitHub HTTP API to list open issues for %s", repoPath)
		assigneeFilter := ""
		if assignedOnly {
			assigneeFilter = "*"
		}
		opts := &github.IssueListByRepoOptions{
			State:    "open",
			Assignee: assigneeFilter,
			ListOptions: github.ListOptions{
				PerPage: defaultIssueAPIPerPage,
			},
		}
		issues, _, errAPI := client.Issues.ListByRepo(ctx, owner, repoName, opts)
		return issues, errAPI
	}
	return nil, fmt.Errorf("gh command failed (%w) and github client is nil", err)
}

var listOpenIssuesProvider = func(ctx context.Context, client *github.Client, owner, repoName string) ([]*github.Issue, error) {
	return listOpenIssuesWithFilter(ctx, client, owner, repoName, true)
}

var listAllOpenIssuesProvider = func(ctx context.Context, client *github.Client, owner, repoName string) ([]*github.Issue, error) {
	return listOpenIssuesWithFilter(ctx, client, owner, repoName, false)
}

var (
	pollingInterval          = 5 * time.Second
	pollingTimeout           = 5 * time.Minute
	peerNotifyMaxAttempts    = 5
	peerNotifyInitialBackoff = 1 * time.Second
	peerNotifyMaxBackoff     = 10 * time.Second
	shaMutex                 sync.RWMutex
)

// We live dangerously
const (
	agyInteractivePrefix       = "agy --dangerously-skip-permissions --prompt-interactive"
	defaultIssueStartupCommand = `agy --dangerously-skip-permissions --prompt-interactive "Take a look at the status of this issue - if the label matches any of the workflows in the brotherlogic/seraphine project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"`
	defaultBranchRef           = ""
	DevpodLabelPrefix          = "sh.loft.devpod.workspace.id="
	VscLabelPrefix             = "dev.containers.id="
)

type config struct {
	once                 bool
	containerList        string
	maxIssueContainers   int
	startupCommand       string
	maxConcurrency       int
	port                 int
	hassURL              string
	hassToken            string
	eurorackSwitchEntity string
	eurorackMIDIDevice   string
	eurorackAudioDevice  string
	eurorackMIDITimeout  time.Duration
}

func hasLabelPrefix(issue *github.Issue, prefix string) bool {
	if issue == nil {
		return false
	}
	for _, label := range issue.Labels {
		if strings.HasPrefix(label.GetName(), prefix) {
			return true
		}
	}
	return false
}

func hasLabel(issue *github.Issue, name string) bool {
	if issue == nil {
		return false
	}
	for _, label := range issue.Labels {
		if label.GetName() == name {
			return true
		}
	}
	return false
}

func isEurorackIssue(issue *github.Issue) bool {
	return hasLabelPrefix(issue, "eurorack-")
}

func isSeraphineIssue(issue *github.Issue) bool {
	return hasLabelPrefix(issue, "seraphine")
}

func eurorackStartupCommand(issueNum int) string {
	return fmt.Sprintf(`%s "Take a look at the status of issue #%d - if the label matches any of the workflows in the brotherlogic/eurorack project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"`, agyInteractivePrefix, issueNum)
}

// globalCache is a thread-safe in-memory cache protected by sync.RWMutex inside package server.
var globalCache = server.NewCache()

func initCache() *server.Cache {
	return globalCache
}

// parseOwnerRepo extracts the repository owner and name from various Git URL formats
// (e.g. SSH URLs, HTTP URLs, owner/repo strings, or branch-suffixed URLs).
func parseOwnerRepo(repoStr string) (string, string, error) {
	s := repoStr
	s = strings.TrimPrefix(s, "git@")
	s = strings.TrimSuffix(s, ".git")
	if idx := strings.Index(s, "@"); idx != -1 {
		s = s[:idx]
	}
	if idx := strings.Index(s, ":"); idx != -1 {
		s = s[idx+1:]
	}
	if u, err := url.Parse(s); err == nil && u.Path != "" {
		s = u.Path
	}
	s = strings.TrimPrefix(s, "/")
	// Strip subpaths like /issues/, /pull/, /discussions/ if present
	for _, subpath := range []string{"/issues/", "/pull/", "/discussions/"} {
		if idx := strings.Index(s, subpath); idx != -1 {
			s = s[:idx]
		}
	}
	parts := strings.Split(s, "/")
	if len(parts) >= 2 {
		return parts[len(parts)-2], parts[len(parts)-1], nil
	}
	return "", "", fmt.Errorf("invalid repo string: %s", repoStr)
}

type ghGitClient struct{}

func (g *ghGitClient) BranchExists(ctx context.Context, repo, branch string) (bool, error) {
	owner, repoName, err := parseOwnerRepo(repo)
	if err != nil {
		return false, err
	}
	client, err := gitHubClientProvider()
	if err != nil {
		return false, err
	}
	_, _, err = client.Repositories.GetBranch(ctx, owner, repoName, branch, false)
	if err == nil {
		return true, nil
	}
	return false, nil
}

func (g *ghGitClient) CreateBranch(ctx context.Context, repo, newBranch, baseBranch string) error {
	owner, repoName, err := parseOwnerRepo(repo)
	if err != nil {
		return err
	}
	client, err := gitHubClientProvider()
	if err != nil {
		return err
	}
	return ensureIssueBranchExists(ctx, client, owner, repoName, newBranch)
}

func (g *ghGitClient) GetDefaultBranch(ctx context.Context, repo string) (string, error) {
	owner, repoName, err := parseOwnerRepo(repo)
	if err != nil {
		return "main", err
	}
	client, err := gitHubClientProvider()
	if err != nil {
		return "main", err
	}
	r, _, err := client.Repositories.Get(ctx, owner, repoName)
	if err != nil {
		return "main", err
	}
	return r.GetDefaultBranch(), nil
}

var triggerRunChan = make(chan struct{}, 1)

func triggerRunLoop() {
	select {
	case triggerRunChan <- struct{}{}:
	default:
	}
}

func startGRPCServer(port int, cache *server.Cache) (*grpc.Server, error) {
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, fmt.Errorf("failed to listen: %w", err)
	}
	s := grpc.NewServer()
	srv := server.NewServer(cache, &ghGitClient{})
	srv.SetOnUpReceived(triggerRunLoop)
	proto.RegisterManagerServiceServer(s, srv)
	go func() {
		if err := s.Serve(lis); err != nil {
			log.Printf("gRPC server stopped: %v", err)
		}
	}()
	return s, nil
}

func syncCacheWithRunning(running map[string]bool) {
	// 1. For each running container, make sure it is in the cache as RUNNING (if not already STARTING/RUNNING)
	for cid := range running {
		existing := globalCache.List()
		var found *proto.DevcontainerConfig
		for _, c := range existing {
			if c.Id == cid {
				found = c
				break
			}
		}

		if found != nil {
			if found.State != proto.State_DCM_READY && found.State != proto.State_DCM_CREATING {
				found.State = proto.State_DCM_READY
				globalCache.Update(cid, found)
			}
		} else {
			// Not in cache, let's try to infer repo url and branch
			repoURL := ""
			branchOrIssue := ""
			var issueNum int32
			if idx := strings.LastIndex(cid, "-"); idx != -1 {
				if val, err := strconv.ParseInt(cid[idx+1:], 10, 32); err == nil {
					branchOrIssue = cid[idx+1:]
					issueNum = int32(val)
				}
			}
			var identifier *proto.Identifier
			if issueNum > 0 {
				identifier = &proto.Identifier{
					Id: &proto.Identifier_IssueNumber{IssueNumber: issueNum},
				}
			}
			globalCache.Update(cid, &proto.DevcontainerConfig{
				Id:      cid,
				Request: &proto.UpRequest{Repo: repoURL, Branch: branchOrIssue, Identifier: identifier},
				State:   proto.State_DCM_READY,
			})
		}
	}

	// 2. Remove containers from cache that are NOT in devpod list and not in STARTING/RECEIVED status
	for _, c := range globalCache.List() {
		if !running[c.Id] && c.State != proto.State_DCM_CREATING && c.State != proto.State_DCM_RECEIVED {
			globalCache.Delete(c.Id)
		}
	}
}

func parseFlags(args []string) (*config, error) {
	fs := flag.NewFlagSet("devcontainer-manager", flag.ContinueOnError)
	once := fs.Bool("once", false, "Run once and exit")
	containerList := fs.String("container_list", "container.list.template", "The list of containers to run")
	maxIssueContainers := fs.Int("max_issue_containers", 5, "Maximum number of concurrent running issue containers")
	startupCommand := fs.String("startup_command", "", "Command to inject into the container's tmux session on startup")
	maxConcurrency := fs.Int("max-concurrency", 10, "Maximum concurrency limit")
	port := fs.Int("port", 50051, "The port to run the gRPC server on")
	hassURL := fs.String("hass_url", os.Getenv("HASS_URL"), "Home Assistant base URL (env: HASS_URL)")
	hassToken := fs.String("hass_token", os.Getenv("HASS_TOKEN"), "Home Assistant long-lived access token (env: HASS_TOKEN)")
	eurorackSwitchEntity := fs.String("eurorack_switch_entity", os.Getenv("EURORACK_SWITCH_ENTITY"), "Home Assistant switch entity ID for Eurorack power (env: EURORACK_SWITCH_ENTITY)")
	eurorackMIDIDevice := fs.String("eurorack_midi_device", os.Getenv("EURORACK_MIDI_DEVICE"), "Optional substring filter for USB MIDI output device (env: EURORACK_MIDI_DEVICE)")
	eurorackAudioDevice := fs.String("eurorack_audio_device", os.Getenv("EURORACK_AUDIO_DEVICE"), "Optional substring filter for ALSA audio capture device (env: EURORACK_AUDIO_DEVICE)")
	eurorackMIDITimeout := fs.Duration("eurorack_midi_timeout", 60*time.Second, "Timeout waiting for Eurorack USB MIDI output device to enumerate")

	err := fs.Parse(args)
	if err != nil {
		return nil, err
	}

	var startupCmdVal string
	if startupCommand != nil {
		startupCmdVal = *startupCommand
	}

	return &config{
		once:                 *once,
		containerList:        *containerList,
		maxIssueContainers:   *maxIssueContainers,
		startupCommand:       startupCmdVal,
		maxConcurrency:       *maxConcurrency,
		port:                 *port,
		hassURL:              *hassURL,
		hassToken:            *hassToken,
		eurorackSwitchEntity: *eurorackSwitchEntity,
		eurorackMIDIDevice:   *eurorackMIDIDevice,
		eurorackAudioDevice:  *eurorackAudioDevice,
		eurorackMIDITimeout:  *eurorackMIDITimeout,
	}, nil
}

func main() {
	cfg, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing flags: %v\n", err)
		os.Exit(1)
	}

	port := cfg.port
	if port <= 0 {
		port = 50051
	}
	srv, err := startGRPCServer(port, globalCache)
	if err != nil {
		log.Fatalf("Failed to start gRPC server: %v", err)
	}
	defer srv.GracefulStop()

	go startPeriodicDiskCleanup(context.Background(), 1*time.Hour)

	for {
		err := run(context.Background(), cfg)
		if err != nil {
			log.Printf("Error: %v", err)
		}

		if cfg.once {
			break
		}

		select {
		case <-triggerRunChan:
		case <-time.After(time.Minute * 5):
		}
	}
}

func run(ctx context.Context, cfg *config) error {
	// wg is used to coordinate and wait for all concurrent background goroutines
	// that handle the readiness-polling and startup-command injection for newly
	// started or recreated devcontainers, preventing goroutine leaks before run() exits.
	var wg sync.WaitGroup
	data, err := os.ReadFile(cfg.containerList)
	if err != nil {
		return fmt.Errorf("failed to read container list: %w", err)
	}

	lines := strings.Split(string(data), "\n")
	var repos []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			repos = append(repos, line)
		}
	}

	projectRepoMap := make(map[string]string)
	for _, repo := range repos {
		parts := strings.Split(repo, "/")
		pID := parts[len(parts)-1]
		projectRepoMap[pID] = repo
	}

	// Get running devcontainers
	workspaces, err := listDevpodWorkspaces()
	if err != nil {
		return fmt.Errorf("failed to list devcontainers: %w", err)
	}

	running := make(map[string]bool)
	dockerContainers, dockerErr := listRunningDockerContainers()
	if dockerErr != nil {
		log.Printf("Warning: failed to list running docker containers: %v. Falling back to devpod workspace list.", dockerErr)
		for _, w := range workspaces {
			running[w.ID] = true
		}
	} else {
		for _, w := range workspaces {
			if isWorkspaceRunningInDocker(w, dockerContainers) {
				running[w.ID] = true
			}
		}
	}
	syncCacheWithRunning(running)

	// Defer sorting until running base containers are known so pushed_at refreshes
	// can be skipped when all base devcontainers are already active.
	if hasUnstartedRepo(repos, running) {
		sortReposByLastUpdated(repos)
	} else {
		log.Printf("All base devcontainers are already running; skipping pushed_at refresh.")
		sortReposFromCache(repos)
	}

	// Process manual Up requests that are in DCM_RECEIVED state
	maxConcurrencyLimit := cfg.maxConcurrency
	if maxConcurrencyLimit <= 0 {
		maxConcurrencyLimit = 10
	}
	manualSem := make(chan struct{}, maxConcurrencyLimit)

	for _, c := range globalCache.List() {
		if c.State == proto.State_DCM_RECEIVED {
			globalCache.SetManual(c.Id, true)
			// Update state to DCM_CREATING to lock it
			c.State = proto.State_DCM_CREATING
			globalCache.Update(c.Id, c)

			manualSem <- struct{}{}
			wg.Add(1)
			go processManualUpRequest(ctx, c, &wg, cfg, manualSem)
		}
	}

	trackedSHAs := loadTrackedSHAs()
	trackedSHAsChanged := false
	client, clientErr := gitHubClientProvider()
	if clientErr != nil {
		log.Printf("Warning: failed to get GitHub client: %v. Change detection will be bypassed.", clientErr)
	}

	type fetchedIssueResult struct {
		issue *github.Issue
		resp  *github.Response
		err   error
	}
	fetchedIssues := make(map[string]fetchedIssueResult)

	eurorackManager := eurorackManagerProvider()
	powerCtrl := eurorackPowerControllerProvider(cfg)
	hwProbe := eurorackHardwareProbeProvider(cfg)

	wsInfos := make([]eurorack.WorkspaceInfo, 0, len(workspaces))
	for _, w := range workspaces {
		info := eurorack.WorkspaceInfo{ID: w.ID}
		if projectID, issueNum, ok := parsePeerID(w.ID); ok {
			if repo, exists := projectRepoMap[projectID]; exists && repo != "" {
				info.Repo = repo
				info.IssueNumber = issueNum
			}
		}
		wsInfos = append(wsInfos, info)
	}

	var issueLookup func(repo string, issueNum int) (open bool, hasEurorackLabel bool, hasContainerReady bool, err error)
	if client != nil {
		issueLookup = func(repo string, issueNum int) (bool, bool, bool, error) {
			parts := strings.Split(repo, "/")
			if len(parts) != 2 {
				return false, false, false, fmt.Errorf("invalid repo %q", repo)
			}
			owner, repoName := parts[0], parts[1]
			cid := fmt.Sprintf("%s-%d", repoName, issueNum)
			res, ok := fetchedIssues[cid]
			if !ok {
				issue, resp, errGet := getIssueWithRetry(ctx, client, owner, repoName, issueNum)
				res = fetchedIssueResult{issue: issue, resp: resp, err: errGet}
				fetchedIssues[cid] = res
			}
			if res.err != nil {
				return false, false, false, res.err
			}
			return res.issue.GetState() == "open", isEurorackIssue(res.issue), hasLabel(res.issue, "container-ready"), nil
		}
	}

	if eurorackManager != nil {
		if recErr := eurorackManager.Reconcile(running, wsInfos, issueLookup); recErr != nil {
			log.Printf("Warning: failed to reconcile Eurorack state: %v", recErr)
		}
		if active := eurorackManager.Active(); active != nil {
			markCacheContainerEurorack(active.ContainerID)
		}
	}

	maxConcurrency := cfg.maxConcurrency
	if maxConcurrency <= 0 {
		maxConcurrency = 10
	}
	sem := make(chan struct{}, maxConcurrency)

	validIssueContainers := make(map[string]bool)
	var stateMu sync.Mutex
	var loopWg sync.WaitGroup

	for _, repo := range repos {
		sem <- struct{}{}
		loopWg.Add(1)
		go func(repo string) {
			defer func() { <-sem }()
			defer loopWg.Done()
			defer func() {
				if r := recover(); r != nil {
					logWithPrefix(repo, "Recovered from panic: %v", r)
				}
			}()

			parts := strings.Split(repo, "/")
			id := parts[len(parts)-1]
			log.Printf("DEBUG: repo is %s, client is nil? %v", repo, client == nil)

			stateMu.Lock()
			isAlreadyRunning := running[id]
			stateMu.Unlock()

			if !isAlreadyRunning {
				logWithPrefix(repo, "Starting devcontainer")
				container := &proto.DevcontainerConfig{
					Id:      id,
					Request: &proto.UpRequest{Repo: fmt.Sprintf("git@github.com:%s", repo), Branch: defaultBranchRef},
					State:   proto.State_DCM_CREATING,
				}
				globalCache.Update(id, container)

				out, err := runCommandWithLog(repo, devpodExe, "up", fmt.Sprintf("git@github.com:%s", repo), "--id", id, "--ide", "none")
				if err != nil {
					logWithPrefix(repo, "Failed to start devcontainer: %v (output: %s)", err, string(out))
					container.State = proto.State_DCM_FAILED
					container.ErrorMessage = err.Error()
					globalCache.Update(id, container)
					// Delete container so it can be re-provisioned from head next time
					if delErr := deleteContainer(repo, id); delErr != nil {
						logWithPrefix(repo, "Warning: failed to delete failed devcontainer %s: %v", id, delErr)
					}
					// Ensure the failed status remains in the cache for dashboard visibility despite the container deletion
					globalCache.Update(id, container)
				} else {
					container.State = proto.State_DCM_READY
					globalCache.Update(id, container)
					if cfg.startupCommand != "" {
						wg.Add(1)
						go func(cid string) {
							defer wg.Done()
							if err := injectStartupCommand(ctx, repo, cid, cfg.startupCommand, proto.Harness_HARNESS_ANTIGRAVITY); err != nil {
								logWithPrefix(repo, "ERROR: Failed to inject startup command for container %s: %v", cid, err)
							}
						}(id)
					}
					if client != nil {
						compositeSHA, found, err := getRepoCompositeSHA(ctx, client, repo, defaultBranchRef)
						if err == nil && found {
							updateAndSaveRepoSHA(repo, compositeSHA, trackedSHAs)
						} else if err != nil {
							logWithPrefix(repo, "Warning: failed to get composite SHA: %v", err)
						}
					}
					renameDockerContainer(id)
				}
			} else {
				if client != nil {
					compositeSHA, found, err := getRepoCompositeSHA(ctx, client, repo, defaultBranchRef)
					if err != nil {
						logWithPrefix(repo, "Warning: failed to get composite SHA: %v", err)
					} else if found {
						lastSeen, exists := getTrackedSHA(repo, trackedSHAs)
						if !exists {
							logWithPrefix(repo, "Initial tracking established at %s", compositeSHA)
							updateAndSaveRepoSHA(repo, compositeSHA, trackedSHAs)
						} else if lastSeen != compositeSHA {
							logWithPrefix(repo, "Detected devcontainer configuration/script change! Recreating container...")
							logWithPrefix(repo, "Old tracking: %s", lastSeen)
							logWithPrefix(repo, "New tracking: %s", compositeSHA)

							err := recreateContainer(ctx, repo, id, cfg.startupCommand, &wg)
							if err != nil {
								logWithPrefix(repo, "Failed to recreate devcontainer: %v", err)
							} else {
								updateAndSaveRepoSHA(repo, compositeSHA, trackedSHAs)
							}
						}
					}
				}
			}

			// Issue-scanning and launching loop for per-issue devcontainers
			if client != nil {
				parts := strings.Split(repo, "/")
				if len(parts) == 2 {
					owner, repoName := parts[0], parts[1]
					issues, err := listOpenIssuesProvider(ctx, client, owner, repoName)
					if err != nil {
						log.Printf("Warning: failed to list issues for %s: %v", repo, err)
					} else {
						log.Printf("DEBUG: Successfully fetched %d issues for %s", len(issues), repo)
						for _, issue := range issues {
							isEurorack := isEurorackIssue(issue)
							if !isEurorack && !isSeraphineIssue(issue) {
								continue
							}

							if len(issue.Assignees) == 0 && issue.GetAssignee() == nil {
								continue
							}

							issueNumber := issue.GetNumber()
							containerID := fmt.Sprintf("%s-%d", id, issueNumber)

							stateMu.Lock()
							isIssueRunning := running[containerID]
							stateMu.Unlock()

							if isEurorack && !isIssueRunning {
								if hasLabel(issue, "container-failed") {
									logWithPrefix(repo, "Skipping failed Eurorack issue #%d (%s) to avoid retry/power-cycle loop.", issueNumber, containerID)
									continue
								}
								if eurorackManager == nil || !eurorackManager.TryAcquire(containerID, repo, issueNumber) {
									logWithPrefix(repo, "Deferring Eurorack issue #%d (%s): another Eurorack container holds the active slot.", issueNumber, containerID)
									continue
								}

								stateMu.Lock()
								validIssueContainers[containerID] = true
								delete(fetchedIssues, containerID)
								stateMu.Unlock()

								log.Printf("Discovered new issue #%d labeled 'eurorack-' in %s. Provisioning exclusive Eurorack container...", issueNumber, repo)
								adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-creating", []string{"container-ready", "container-failed", "container-asleep"}, "provisioning eurorack container for issue")

								// Step A: HA Power-On + USB MIDI Readiness Gate.
								if powerCtrl == nil {
									powerErr := errors.New("eurorack power controller is nil")
									logWithPrefix(repo, "Eurorack power-on failed for issue #%d: %v", issueNumber, powerErr)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("eurorack power-on failed: %v", powerErr))
									wg.Add(1)
									go func(iNum int, e error) {
										defer wg.Done()
										reportEurorackFailure(ctx, client, eurorackPowerOnFailedTitle, owner, repoName, iNum, e, "Stage: Home Assistant switch/turn_on")
									}(issueNumber, powerErr)
									continue
								}
								if turnOnErr := powerCtrl.TurnOn(ctx); turnOnErr != nil {
									logWithPrefix(repo, "Eurorack HA power-on failed for issue #%d: %v", issueNumber, turnOnErr)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("eurorack power-on failed: %v", turnOnErr))
									wg.Add(1)
									go func(iNum int, e error) {
										defer wg.Done()
										reportEurorackFailure(ctx, client, eurorackPowerOnFailedTitle, owner, repoName, iNum, e, "Stage: Home Assistant switch/turn_on")
									}(issueNumber, turnOnErr)
									continue
								}
								if hwProbe == nil {
									midiErr := errors.New("eurorack hardware probe is nil")
									logWithPrefix(repo, "Eurorack USB MIDI check failed for issue #%d: %v", issueNumber, midiErr)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("USB MIDI readiness check failed: %v", midiErr))
									wg.Add(1)
									go func(iNum int, e error) {
										defer wg.Done()
										reportEurorackFailure(ctx, client, eurorackPowerOnFailedTitle, owner, repoName, iNum, e, "Stage: USB MIDI output readiness check")
									}(issueNumber, midiErr)
									continue
								}
								midiDev, midiErr := hwProbe.WaitForUSBMIDIOut(ctx)
								if midiErr != nil {
									logWithPrefix(repo, "Eurorack USB MIDI output readiness failed for issue #%d: %v", issueNumber, midiErr)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("USB MIDI readiness check failed: %v", midiErr))
									wg.Add(1)
									go func(iNum int, e error) {
										defer wg.Done()
										reportEurorackFailure(ctx, client, eurorackPowerOnFailedTitle, owner, repoName, iNum, e, "Stage: USB MIDI output readiness check")
									}(issueNumber, midiErr)
									continue
								}
								logWithPrefix(repo, "Confirmed Eurorack USB MIDI output ready: %s", midiDev)

								// Step B: Audio Input Check (non-HA failure leaves switch untouched).
								audioDev, audioErr := hwProbe.CheckAudioInput(ctx)
								if audioErr != nil {
									logWithPrefix(repo, "Eurorack audio input check failed for issue #%d (leaving HA switch untouched): %v", issueNumber, audioErr)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("audio input check failed: %v", audioErr))
									wg.Add(1)
									go func(iNum int, e error) {
										defer wg.Done()
										reportStartupFailure(ctx, client, owner, repoName, "", iNum, e, "Eurorack audio capture device unavailable")
									}(issueNumber, audioErr)
									continue
								}
								logWithPrefix(repo, "Confirmed Eurorack audio capture device ready: %s", audioDev)

								// Step C: Branch + Scoped devpod up (non-HA failure leaves switch untouched).
								slug, err := deriveFeatureSlug(issue.GetTitle())
								if err != nil {
									log.Printf("Failed to derive branch slug for Eurorack issue %d: %v", issueNumber, err)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("failed to derive branch slug: %v", err))
									wg.Add(1)
									go func(iNum int, e error) {
										defer wg.Done()
										reportStartupFailure(ctx, client, owner, repoName, "", iNum, e, "")
									}(issueNumber, err)
									continue
								}

								branchName := fmt.Sprintf("feature/%s_%d", slug, issueNumber)
								err = ensureIssueBranchExists(ctx, client, owner, repoName, branchName)
								if err != nil {
									log.Printf("Failed to ensure Eurorack issue branch %s exists: %v", branchName, err)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("failed to ensure issue branch %s exists: %v", branchName, err))
									wg.Add(1)
									go func(bName string, iNum int, e error) {
										defer wg.Done()
										reportStartupFailure(ctx, client, owner, repoName, bName, iNum, e, "")
									}(branchName, issueNumber, err)
									continue
								}

								repoURL := fmt.Sprintf("git@github.com:%s/%s@%s", owner, repoName, branchName)
								reqProto := &proto.UpRequest{
									Repo:   repoURL,
									Branch: branchName,
									Identifier: &proto.Identifier{
										Id: &proto.Identifier_IssueNumber{IssueNumber: int32(issueNumber)},
									},
								}

								extraEnv, cleanupWrapper, envErr := prepareEurorackDevpodEnv()
								if envErr != nil {
									logWithPrefix(repo, "Failed to prepare scoped docker wrapper for Eurorack issue %d (leaving HA switch untouched): %v", issueNumber, envErr)
									globalCache.Update(containerID, &proto.DevcontainerConfig{
										Id:           containerID,
										Request:      reqProto,
										State:        proto.State_DCM_FAILED,
										ErrorMessage: envErr.Error(),
										IsEurorack:   true,
									})
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("failed to prepare docker wrapper: %v", envErr))
									wg.Add(1)
									go func(bName string, iNum int, e error) {
										defer wg.Done()
										reportStartupFailure(ctx, client, owner, repoName, bName, iNum, e, "")
									}(branchName, issueNumber, envErr)
									continue
								}

								logWithPrefix(repo, "Launching Eurorack issue container %s on branch %s", containerID, branchName)
								globalCache.Update(containerID, &proto.DevcontainerConfig{
									Id:         containerID,
									Request:    reqProto,
									State:      proto.State_DCM_CREATING,
									IsEurorack: true,
								})

								out, err := func() ([]byte, error) {
									defer cleanupWrapper()
									return runCommandWithLogEnv(repo, extraEnv, devpodExe, "up", repoURL, "--id", containerID, "--ide", "none", "--recreate")
								}()
								if err != nil {
									logWithPrefix(repo, "Failed to launch Eurorack devcontainer for issue %d (leaving HA switch untouched): %v (output: %s)", issueNumber, err, string(out))
									failedCfg := &proto.DevcontainerConfig{
										Id:           containerID,
										Request:      reqProto,
										State:        proto.State_DCM_FAILED,
										ErrorMessage: err.Error(),
										IsEurorack:   true,
									}
									globalCache.Update(containerID, failedCfg)
									if delErr := deleteContainer(repo, containerID); delErr != nil {
										logWithPrefix(repo, "Warning: failed to delete failed Eurorack devcontainer %s: %v", containerID, delErr)
									}
									globalCache.Update(containerID, failedCfg)
									if relErr := eurorackManager.ReleaseFailed(containerID); relErr != nil {
										logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", containerID, relErr)
									}
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("devpod up failed: %v", err))
									wg.Add(1)
									go func(bName string, iNum int, e error, output string) {
										defer wg.Done()
										reportStartupFailure(ctx, client, owner, repoName, bName, iNum, e, output)
									}(branchName, issueNumber, err, string(out))
									continue
								}

								// Step D: Prompt Injection & Health Promotion.
								globalCache.Update(containerID, &proto.DevcontainerConfig{
									Id:         containerID,
									Request:    reqProto,
									State:      proto.State_DCM_READY,
									IsEurorack: true,
								})
								stateMu.Lock()
								running[containerID] = true
								stateMu.Unlock()

								adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-ready", []string{"container-creating", "container-failed", "container-asleep"}, "devpod up succeeded")

								if issue.CreatedAt != nil {
									wg.Add(1)
									go func(iNum int, t time.Time) {
										defer wg.Done()
										if err := postLatencyComment(ctx, client, owner, repoName, iNum, t); err != nil {
											logWithPrefix(repo, "Warning: failed to post latency comment for issue %d: %v", iNum, err)
										}
									}(issueNumber, issue.CreatedAt.Time)
								}
								renameDockerContainer(containerID)
								cmdToInject := cfg.startupCommand
								if cmdToInject == "" {
									cmdToInject = eurorackStartupCommand(issueNumber)
								}
								wg.Add(1)
								go func(cid string, iNum int, bName string, rProto *proto.UpRequest) {
									defer wg.Done()
									if err := injectStartupCommand(ctx, repo, cid, cmdToInject, proto.Harness_HARNESS_ANTIGRAVITY); err != nil {
										logWithPrefix(repo, "ERROR: Failed to inject startup command for Eurorack container %s (leaving HA switch untouched): %v", cid, err)
										if relErr := eurorackManager.ReleaseFailed(cid); relErr != nil {
											logWithPrefix(repo, "Warning: failed to release Eurorack slot for %s: %v", cid, relErr)
										}
										failedCfg := &proto.DevcontainerConfig{
											Id:           cid,
											Request:      rProto,
											State:        proto.State_DCM_FAILED,
											ErrorMessage: err.Error(),
											IsEurorack:   true,
										}
										globalCache.Update(cid, failedCfg)
										stateMu.Lock()
										delete(running, cid)
										stateMu.Unlock()

										if client != nil && owner != "" && repoName != "" && iNum > 0 {
											adjustIssueLabels(ctx, client, owner, repoName, iNum, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("startup command injection failed: %v", err))
										}
										if delErr := deleteContainer(repo, cid); delErr != nil {
											logWithPrefix(repo, "Warning: failed to delete failed Eurorack devcontainer %s: %v", cid, delErr)
										}
										globalCache.Update(cid, failedCfg)
										if client != nil && owner != "" && repoName != "" {
											reportStartupFailure(ctx, client, owner, repoName, bName, iNum, err, "")
										}
										return
									}
									if err := eurorackManager.MarkHealthy(cid); err != nil {
										logWithPrefix(repo, "Warning: failed to mark Eurorack container %s healthy: %v", cid, err)
									}
								}(containerID, issueNumber, branchName, reqProto)

								compositeSHA, found, err := getRepoCompositeSHA(ctx, client, repo, branchName)
								if err == nil && found {
									updateAndSaveRepoSHA(containerID, compositeSHA, trackedSHAs)
								} else if err != nil {
									logWithPrefix(repo, "Warning: failed to get composite SHA for Eurorack issue container %s on branch %s: %v", containerID, branchName, err)
								}
								continue
							}

							stateMu.Lock()
							validIssueContainers[containerID] = true
							if !isIssueRunning {
								delete(fetchedIssues, containerID)
							}
							stateMu.Unlock()

							if !isIssueRunning {
								log.Printf("Discovered new issue #%d labeled 'seraphine' in %s. Provisioning container...", issueNumber, repo)
								adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-creating", []string{"container-ready", "container-failed", "container-asleep"}, "provisioning container for issue")

								slug, err := deriveFeatureSlug(issue.GetTitle())
								if err != nil {
									log.Printf("Failed to derive branch slug for issue %d: %v", issueNumber, err)
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("failed to derive branch slug: %v", err))
									go reportStartupFailure(ctx, client, owner, repoName, "", issueNumber, err, "")
									continue
								}

								branchName := fmt.Sprintf("feature/%s_%d", slug, issueNumber)
								err = ensureIssueBranchExists(ctx, client, owner, repoName, branchName)
								if err != nil {
									log.Printf("Failed to ensure issue branch %s exists: %v", branchName, err)
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("failed to ensure issue branch %s exists: %v", branchName, err))
									go reportStartupFailure(ctx, client, owner, repoName, branchName, issueNumber, err, "")
									continue
								}

								repoURL := fmt.Sprintf("git@github.com:%s/%s@%s", owner, repoName, branchName)
								logWithPrefix(repo, "Launching issue container %s on branch %s", containerID, branchName)
								container := &proto.DevcontainerConfig{
									Id: containerID,
									Request: &proto.UpRequest{
										Repo:   repoURL,
										Branch: branchName,
										Identifier: &proto.Identifier{
											Id: &proto.Identifier_IssueNumber{IssueNumber: int32(issueNumber)},
										},
									},
									State: proto.State_DCM_CREATING,
								}
								globalCache.Update(containerID, container)

								// Use --recreate to ensure we pull the freshest version of the container from head, avoiding stale caches.
								out, err := runCommandWithLog(repo, devpodExe, "up", repoURL, "--id", containerID, "--ide", "none", "--recreate")
								if err != nil {
									logWithPrefix(repo, "Failed to launch devcontainer for issue %d: %v (output: %s)", issueNumber, err, string(out))
									container.State = proto.State_DCM_FAILED
									container.ErrorMessage = err.Error()
									globalCache.Update(containerID, container)
									// Delete container so it can be re-provisioned from head next time
									if delErr := deleteContainer(repo, containerID); delErr != nil {
										logWithPrefix(repo, "Warning: failed to delete failed devcontainer %s: %v", containerID, delErr)
									}
									// Ensure the failed status remains in the cache for dashboard visibility despite the container deletion
									globalCache.Update(containerID, container)
									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("devpod up failed: %v", err))
									go reportStartupFailure(ctx, client, owner, repoName, branchName, issueNumber, err, string(out))
								} else {
									container.State = proto.State_DCM_READY
									globalCache.Update(containerID, container)
									stateMu.Lock()
									running[containerID] = true
									stateMu.Unlock()

									adjustIssueLabels(ctx, client, owner, repoName, issueNumber, "container-ready", []string{"container-creating", "container-failed", "container-asleep"}, "devpod up succeeded")

									if issue.CreatedAt != nil {
										wg.Add(1)
										go func(iNum int, t time.Time) {
											defer wg.Done()
											if err := postLatencyComment(ctx, client, owner, repoName, iNum, t); err != nil {
												logWithPrefix(repo, "Warning: failed to post latency comment for issue %d: %v", iNum, err)
											}
										}(issueNumber, issue.CreatedAt.Time)
									}
									renameDockerContainer(containerID)
									cmdToInject := cfg.startupCommand
									if cmdToInject == "" {
										cmdToInject = fmt.Sprintf(`agy --dangerously-skip-permissions --prompt-interactive "Take a look at the status of issue #%d - if the label matches any of the workflows in the brotherlogic/seraphine project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"`, issueNumber)
									}
									wg.Add(1)
									go func(cid string, iNum int, bName string) {
										defer wg.Done()
										if err := injectStartupCommand(ctx, repo, cid, cmdToInject, proto.Harness_HARNESS_ANTIGRAVITY); err != nil {
											logWithPrefix(repo, "ERROR: Failed to inject startup command for container %s: %v", cid, err)
											container.State = proto.State_DCM_FAILED
											container.ErrorMessage = err.Error()
											globalCache.Update(cid, container)

											if client != nil && owner != "" && repoName != "" && iNum > 0 {
												adjustIssueLabels(ctx, client, owner, repoName, iNum, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("startup command injection failed: %v", err))
											}
											if delErr := deleteContainer(repo, cid); delErr != nil {
												logWithPrefix(repo, "Warning: failed to delete failed devcontainer %s: %v", cid, delErr)
											}
											globalCache.Update(cid, container)
											if client != nil && owner != "" && repoName != "" {
												go reportStartupFailure(ctx, client, owner, repoName, bName, iNum, err, "")
											}
										}
									}(containerID, issueNumber, branchName)

									compositeSHA, found, err := getRepoCompositeSHA(ctx, client, repo, branchName)
									if err == nil && found {
										updateAndSaveRepoSHA(containerID, compositeSHA, trackedSHAs)
									} else if err != nil {
										logWithPrefix(repo, "Warning: failed to get composite SHA for issue container %s on branch %s: %v", containerID, branchName, err)
									}
								}
							} else {
								if isEurorack {
									markCacheContainerEurorack(containerID)
								}
								slug, err := deriveFeatureSlug(issue.GetTitle())
								if err != nil {
									log.Printf("Failed to derive branch slug for issue %d: %v", issueNumber, err)
									continue
								}

								branchName := fmt.Sprintf("feature/%s_%d", slug, issueNumber)
								compositeSHA, found, err := getRepoCompositeSHA(ctx, client, repo, branchName)
								if err != nil {
									log.Printf("Warning: failed to get composite SHA for issue container %s: %v", containerID, err)
								} else if found {
									lastSeen, exists := getTrackedSHA(containerID, trackedSHAs)
									if !exists {
										log.Printf("Initial tracking established for issue container %s at %s", containerID, compositeSHA)
										updateAndSaveRepoSHA(containerID, compositeSHA, trackedSHAs)
									} else if lastSeen != compositeSHA {
										log.Printf("Detected devcontainer configuration/script change in issue container %s! Recreating container...", containerID)
										log.Printf("Old tracking: %s", lastSeen)
										log.Printf("New tracking: %s", compositeSHA)

										err := recreateIssueContainer(ctx, owner, repoName, branchName, containerID, cfg.startupCommand, isEurorack, hwProbe, &wg)
										if err != nil {
											log.Printf("Failed to recreate devcontainer for issue %d: %v", issueNumber, err)
											wg.Add(1)
											go func(bName string, iNum int, e error) {
												defer wg.Done()
												reportStartupFailure(ctx, client, owner, repoName, bName, iNum, e, "")
											}(branchName, issueNumber, err)
										} else {
											updateAndSaveRepoSHA(containerID, compositeSHA, trackedSHAs)
										}
									}
								}
							}
						}
					}
				}
			}
		}(repo)
	}
	loopWg.Wait()

	// Resource Management & Cleanup Logic for issue containers
	cleanedUpIDs := make(map[string]bool)
	if client != nil {
		workspaces, errList := listDevpodWorkspaces()
		if errList != nil {
			log.Printf("Warning: failed to list devpod workspaces for hibernation and cleanup: %v", errList)
		} else {
			// 1. Hibernation Logic
			type issueContainer struct {
				id          string
				repo        string
				owner       string
				repoName    string
				issueNumber int
				updatedAt   time.Time
			}
			var runningIssues []issueContainer

			for _, w := range workspaces {
				id := w.ID
				if eurorackManager != nil && eurorackManager.IsActive(id) {
					log.Printf("Debug: Skipping hibernation for active Eurorack container %s", id)
					continue
				}
				lastIdx := strings.LastIndex(id, "-")
				if lastIdx == -1 {
					log.Printf("Debug: Skipping devpod %s: ID does not contain a hyphen for issue number separation", id)
					continue
				}
				projectID := id[:lastIdx]
				repo := projectRepoMap[projectID]
				if repo == "" {
					continue
				}
				issueNumber, errNum := strconv.Atoi(id[lastIdx+1:])
				if errNum != nil {
					log.Printf("Debug: Skipping devpod %s: Failed to parse issue number from ID '%s': %v", id, id[lastIdx+1:], errNum)
					continue
				}
				partsRepo := strings.Split(repo, "/")
				if len(partsRepo) == 2 {
					owner, repoName := partsRepo[0], partsRepo[1]
					res, ok := fetchedIssues[id]
					if !ok {
						issue, resp, errGet := getIssueWithRetry(ctx, client, owner, repoName, issueNumber)
						res = fetchedIssueResult{issue: issue, resp: resp, err: errGet}
						fetchedIssues[id] = res
					}
					if res.err == nil {
						if isEurorackIssue(res.issue) {
							log.Printf("Debug: Skipping hibernation for Eurorack issue container %s", id)
							continue
						}
						runningIssues = append(runningIssues, issueContainer{
							id:          id,
							repo:        repo,
							owner:       owner,
							repoName:    repoName,
							issueNumber: issueNumber,
							updatedAt:   res.issue.GetUpdatedAt().Time,
						})
					} else {
						log.Printf("Warning: failed to get issue %d from %s for devpod %s: %v", issueNumber, repo, id, res.err)
					}
				}
			}

			if len(runningIssues) > cfg.maxIssueContainers {
				sort.Slice(runningIssues, func(i, j int) bool {
					return runningIssues[i].updatedAt.Before(runningIssues[j].updatedAt)
				})
				excess := len(runningIssues) - cfg.maxIssueContainers
				for i := 0; i < excess; i++ {
					cRepo := runningIssues[i].repo
					logWithPrefix(cRepo, "Hibernating oldest running issue container: %s", runningIssues[i].id)
					errStop := stopContainer(cRepo, runningIssues[i].id)
					if errStop != nil {
						logWithPrefix(cRepo, "Warning: failed to stop container %s during hibernation: %v", runningIssues[i].id, errStop)
					}
					if client != nil && runningIssues[i].owner != "" && runningIssues[i].repoName != "" && runningIssues[i].issueNumber > 0 {
						// Mark issue container as asleep when hibernating to satisfy maximum concurrent running container limit.
						adjustIssueLabels(ctx, client, runningIssues[i].owner, runningIssues[i].repoName, runningIssues[i].issueNumber, "container-asleep", []string{"container-creating", "container-ready", "container-failed"}, "hibernating issue container")
					}
				}
			}

			// 2. Cleanup Logic
			type cleanupTarget struct {
				id   string
				repo string
			}
			var cleanupTargets []cleanupTarget
			cleanupSet := make(map[string]bool)

			for _, w := range workspaces {
				id := w.ID
				lastIdx := strings.LastIndex(id, "-")
				if lastIdx == -1 {
					continue
				}
				projectID := id[:lastIdx]
				issueNumber, errNum := strconv.Atoi(id[lastIdx+1:])
				repo := projectRepoMap[projectID]
				if errNum != nil || repo == "" {
					continue
				}
				partsRepo := strings.Split(repo, "/")
				if len(partsRepo) != 2 {
					continue
				}
				owner, repoName := partsRepo[0], partsRepo[1]

				res, ok := fetchedIssues[id]
				if !ok {
					issue, resp, errGet := getIssueWithRetry(ctx, client, owner, repoName, issueNumber)
					res = fetchedIssueResult{issue: issue, resp: resp, err: errGet}
					fetchedIssues[id] = res
				}

				shouldCleanup := false
				if res.err == nil {
					if eurorackManager != nil && eurorackManager.IsActive(id) {
						if res.issue.GetState() == "closed" || !isEurorackIssue(res.issue) {
							shouldCleanup = true
						}
					} else if res.issue.GetState() == "closed" {
						shouldCleanup = true
					} else if !globalCache.IsManual(id) {
						if !isSeraphineIssue(res.issue) && !isEurorackIssue(res.issue) {
							shouldCleanup = true
						}
					}
				} else if res.resp != nil && res.resp.StatusCode == http.StatusNotFound {
					shouldCleanup = true
				} else {
					logWithPrefix(repo, "Warning: failed to get issue %d for cleanup check on %s: %v", issueNumber, id, res.err)
				}

				if shouldCleanup {
					cleanupTargets = append(cleanupTargets, cleanupTarget{id: id, repo: repo})
					cleanupSet[id] = true
					cleanedUpIDs[id] = true
				}
			}

			for _, t := range cleanupTargets {
				logWithPrefix(t.repo, "Cleaning up finished/unlabeled issue container: %s", t.id)
				if teardownWithEurorackPowerOff(ctx, client, eurorackManager, powerCtrl, t.repo, t.id, workspaces, cleanupSet, projectRepoMap, running, &stateMu, trackedSHAs, &wg, "cleanup") {
					trackedSHAsChanged = true
				}
			}
		}
	}

	// 3. Extra Cleanup Logic for (a) not in template list (accounting for issues), and (b) use HTTP source
	workspaces, listErr := listDevpodWorkspaces()
	if listErr != nil {
		log.Printf("Warning: failed to list devpod workspaces for extra cleanup: %v", listErr)
	} else {
		validProjectNames := make(map[string]bool)
		for _, r := range repos {
			rParts := strings.Split(r, "/")
			validProjectNames[rParts[len(rParts)-1]] = true
		}

		type extraCleanupTarget struct {
			id           string
			repo         string
			inList       bool
			isHTTPSource bool
		}
		var extraCleanupTargets []extraCleanupTarget
		extraCleanupSet := make(map[string]bool)

		for _, w := range workspaces {
			cName := w.ID
			cSource := w.Source.GitRepository
			if cName == "" || cleanedUpIDs[cName] {
				continue
			}
			if strings.HasSuffix(cName, "-daemon") || w.Source.LocalFolder != "" {
				continue
			}
			// Check (b): Uses HTTP source
			u, errURL := url.Parse(cSource)
			isHTTPSource := errURL == nil && (u.Scheme == "http" || u.Scheme == "https")

			if eurorackManager != nil && eurorackManager.IsActive(cName) && !validIssueContainers[cName] {
				if projectID, _, ok := parsePeerID(cName); ok && validProjectNames[projectID] {
					res, fetched := fetchedIssues[cName]
					isOpenAndEligible := !fetched ||
						(res.err == nil && res.issue != nil && res.issue.GetState() == "open" && isEurorackIssue(res.issue)) ||
						(res.err != nil && (res.resp == nil || res.resp.StatusCode != http.StatusNotFound))
					if isOpenAndEligible {
						validIssueContainers[cName] = true
					}
				}
			}

			// Check (a): Not in the container list (accounting for issues)
			inList := validProjectNames[cName] || validIssueContainers[cName] || globalCache.IsManual(cName)

			if !inList || isHTTPSource {
				cRepo := getRepoForID(cName, projectRepoMap)
				extraCleanupTargets = append(extraCleanupTargets, extraCleanupTarget{
					id:           cName,
					repo:         cRepo,
					inList:       inList,
					isHTTPSource: isHTTPSource,
				})
				extraCleanupSet[cName] = true
			}
		}

		extraExcludePeers := make(map[string]bool, len(cleanedUpIDs)+len(extraCleanupSet))
		for id := range cleanedUpIDs {
			extraExcludePeers[id] = true
		}
		for id := range extraCleanupSet {
			extraExcludePeers[id] = true
		}

		for _, t := range extraCleanupTargets {
			logWithPrefix(t.repo, "Cleaning up container %s (inList: %v, isHTTPSource: %v)", t.id, t.inList, t.isHTTPSource)
			if teardownWithEurorackPowerOff(ctx, client, eurorackManager, powerCtrl, t.repo, t.id, workspaces, extraExcludePeers, projectRepoMap, running, &stateMu, trackedSHAs, &wg, "extra cleanup") {
				trackedSHAsChanged = true
			}
		}
	}

	if trackedSHAsChanged {
		if errSave := saveTrackedSHAs(trackedSHAs); errSave != nil {
			log.Printf("Warning: failed to save tracked SHAs: %v", errSave)
		}
	}

	wg.Wait()
	return nil
}

func processManualUpRequest(ctx context.Context, config *proto.DevcontainerConfig, wg *sync.WaitGroup, cfg *config, sem chan struct{}) {
	defer wg.Done()
	defer func() { <-sem }()

	req := config.Request
	repoURL := req.GetRepo()
	if idx := strings.Index(repoURL, "/issues/"); idx != -1 {
		repoURL = repoURL[:idx]
	}
	repoURL = strings.TrimPrefix(repoURL, "https://github.com/")
	repoURL = strings.TrimPrefix(repoURL, "http://github.com/")
	if idx := strings.Index(repoURL, "github.com:"); idx != -1 {
		repoURL = repoURL[idx+len("github.com:"):]
	}
	if !strings.HasPrefix(repoURL, "git@") {
		repoURL = fmt.Sprintf("git@github.com:%s", repoURL)
	}
	if req.GetBranch() != "" && !strings.HasSuffix(repoURL, "@"+req.GetBranch()) {
		repoURL = fmt.Sprintf("%s@%s", repoURL, req.GetBranch())
	}

	owner, repoName, _ := parseOwnerRepo(req.GetRepo())
	var issueNum int
	if req.GetIdentifier() != nil && req.GetIdentifier().GetIssueNumber() > 0 {
		issueNum = int(req.GetIdentifier().GetIssueNumber())
	}
	client, _ := gitHubClientProvider()

	if client != nil && owner != "" && repoName != "" && issueNum > 0 {
		adjustIssueLabels(ctx, client, owner, repoName, issueNum, "container-creating", []string{"container-ready", "container-failed", "container-asleep"}, "manual container launch initiated")
	}

	// Execute container provisioning logic
	logWithPrefix(config.Id, "Manually launching container %s on repo %s", config.Id, repoURL)
	out, err := runCommandWithLog(config.Id, devpodExe, "up", repoURL, "--id", config.Id, "--ide", "none")

	if client != nil && owner != "" && repoName != "" && issueNum > 0 {
		if err != nil {
			adjustIssueLabels(ctx, client, owner, repoName, issueNum, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("manual container devpod up failed: %v", err))
		} else {
			adjustIssueLabels(ctx, client, owner, repoName, issueNum, "container-ready", []string{"container-creating", "container-failed", "container-asleep"}, "manual container devpod up succeeded")
		}
	}

	if err != nil {
		logWithPrefix(config.Id, "Failed to manually launch devcontainer: %v (output: %s)", err, string(out))
		config.State = proto.State_DCM_FAILED
		config.ErrorMessage = err.Error()
		globalCache.Update(config.Id, config)

		// Delete container so it can be re-provisioned next time
		if delErr := deleteContainer(req.GetRepo(), config.Id); delErr != nil {
			logWithPrefix(config.Id, "Warning: failed to delete failed devcontainer %s: %v", config.Id, delErr)
		}

		if client != nil && owner != "" && repoName != "" {
			go reportStartupFailure(ctx, client, owner, repoName, req.GetBranch(), issueNum, err, string(out))
		}
	} else {
		config.State = proto.State_DCM_READY
		globalCache.Update(config.Id, config)

		renameDockerContainer(config.Id)

		cmdToInject := cfg.startupCommand
		if req.GetHarness() == proto.Harness_HARNESS_PI {
			prompt := req.GetPrompt()
			if prompt == "" {
				if issueNum > 0 {
					prompt = fmt.Sprintf("Take a look at the status of issue #%d - if the label matches any of the workflows in the brotherlogic/seraphine project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work", issueNum)
				} else {
					prompt = "Take a look at the status of this issue - if the label matches any of the workflows in the brotherlogic/seraphine project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"
				}
			}
			cmdToInject = fmt.Sprintf("pi --prompt %s", shellQuote(prompt))
		} else if req.GetPrompt() != "" {
			cmdToInject = fmt.Sprintf("%s %s", agyInteractivePrefix, shellQuote(req.GetPrompt()))
		} else if cmdToInject == "" {
			if issueNum > 0 {
				cmdToInject = fmt.Sprintf(`%s "Take a look at the status of issue #%d - if the label matches any of the workflows in the brotherlogic/seraphine project's .agent/workflows list then you should follow that workflow. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"`, agyInteractivePrefix, issueNum)
			} else {
				cmdToInject = defaultIssueStartupCommand
			}
		}

		if cmdToInject != "" {
			wg.Add(1)
			go func(cid string) {
				defer wg.Done()
				if err := injectStartupCommand(ctx, req.GetRepo(), cid, cmdToInject, req.GetHarness()); err != nil {
					logWithPrefix(cid, "ERROR: Failed to inject startup command for container %s: %v", cid, err)
					config.State = proto.State_DCM_FAILED
					config.ErrorMessage = err.Error()
					globalCache.Update(cid, config)

					if client != nil && owner != "" && repoName != "" && issueNum > 0 {
						adjustIssueLabels(ctx, client, owner, repoName, issueNum, "container-failed", []string{"container-creating", "container-ready", "container-asleep"}, fmt.Sprintf("startup command injection failed: %v", err))
					}
					if delErr := deleteContainer(req.GetRepo(), cid); delErr != nil {
						logWithPrefix(cid, "Warning: failed to delete failed devcontainer %s: %v", cid, delErr)
					}
					// Ensure the failed status remains in the cache for dashboard visibility despite the container deletion
					globalCache.Update(cid, config)
					if client != nil && owner != "" && repoName != "" {
						go reportStartupFailure(ctx, client, owner, repoName, req.GetBranch(), issueNum, err, "")
					}
				}
			}(config.Id)
		}
	}
}

func stopContainer(repo, id string) error {
	stopOut, err := runCommandWithLog(repo, devpodExe, "stop", id)
	if err != nil {
		return fmt.Errorf("%s stop failed: %w (output: %s)", devpodExe, err, string(stopOut))
	}

	logWithPrefix(repo, "Successfully stopped devcontainer %s", id)
	return nil
}

func tokenExtractionCmdDesc(containerID string) string {
	return fmt.Sprintf("%s ssh %s --command \"cat /tmp/token_usage.json\"", devpodExe, containerID)
}

func extractTokenUsage(ctx context.Context, repo, containerID string) *proto.TokenUsage {
	if ctx != nil && ctx.Err() != nil {
		return &proto.TokenUsage{
			Status:        proto.ExtractionStatus_EXTRACTION_FAILED,
			FailureReason: fmt.Sprintf("%s canceled or timed out: %v", tokenExtractionCmdDesc(containerID), ctx.Err()),
		}
	}

	// runCommandWithLog returns combined stdout/stderr output from devpod ssh execution.
	out, err := runCommandWithLog(repo, devpodExe, "ssh", containerID, "--command", "cat /tmp/token_usage.json")
	if ctx != nil && ctx.Err() != nil && err == nil {
		return &proto.TokenUsage{
			Status:        proto.ExtractionStatus_EXTRACTION_FAILED,
			FailureReason: fmt.Sprintf("%s canceled or timed out: %v", tokenExtractionCmdDesc(containerID), ctx.Err()),
		}
	}
	if err != nil {
		outStr := strings.TrimSpace(string(out))
		cmdDesc := tokenExtractionCmdDesc(containerID)
		var reason string
		if outStr != "" {
			reason = fmt.Sprintf("command '%s' failed (%v): %s", cmdDesc, err, outStr)
		} else {
			reason = fmt.Sprintf("command '%s' failed (%v) with no output", cmdDesc, err)
		}
		return &proto.TokenUsage{
			Status:        proto.ExtractionStatus_EXTRACTION_FAILED,
			FailureReason: reason,
		}
	}

	var data struct {
		TotalTokens int64 `json:"total_tokens"`
	}
	if jsonErr := json.Unmarshal(out, &data); jsonErr == nil && data.TotalTokens >= 0 {
		return &proto.TokenUsage{
			TotalTokens: data.TotalTokens,
			Status:      proto.ExtractionStatus_EXTRACTION_SUCCESS,
		}
	}

	outStr := strings.TrimSpace(string(out))
	if val, parseErr := strconv.ParseInt(outStr, 10, 64); parseErr == nil && val >= 0 {
		return &proto.TokenUsage{
			TotalTokens: val,
			Status:      proto.ExtractionStatus_EXTRACTION_SUCCESS,
		}
	}

	cmdDesc := tokenExtractionCmdDesc(containerID)
	if outStr == "" {
		return &proto.TokenUsage{
			Status:        proto.ExtractionStatus_EXTRACTION_FAILED,
			FailureReason: fmt.Sprintf("command '%s' succeeded but returned empty output", cmdDesc),
		}
	}

	return &proto.TokenUsage{
		Status:        proto.ExtractionStatus_EXTRACTION_FAILED,
		FailureReason: fmt.Sprintf("failed to parse token usage output from command '%s': %s", cmdDesc, outStr),
	}
}

func postTokenUsageReport(ctx context.Context, client *github.Client, owner, repoName string, issueNumber int, containerID string, usage *proto.TokenUsage) error {
	if client == nil {
		return fmt.Errorf("github client is nil")
	}

	statusStr := usage.GetStatus().String()
	tokensStr := "N/A"
	if usage.GetStatus() == proto.ExtractionStatus_EXTRACTION_SUCCESS {
		tokensStr = fmt.Sprintf("%d", usage.GetTotalTokens())
	}
	reasonStr := "N/A"
	if usage.GetFailureReason() != "" {
		reasonStr = usage.GetFailureReason()
	}

	body := fmt.Sprintf("### 📊 Devcontainer Closure Token Usage Report\n"+
		"- **Container ID:** `%s`\n"+
		"- **Extraction Status:** `%s`\n"+
		"- **Total Tokens Consumed:** `%s`\n"+
		"- **Notes / Failure Reason:** `%s`",
		containerID, statusStr, tokensStr, reasonStr)

	newComment := &github.IssueComment{Body: &body}
	_, _, err := client.Issues.CreateComment(ctx, owner, repoName, issueNumber, newComment)
	return err
}

// extractAndReportTokenUsage extracts token usage from a running container, updates cache, and reports it to GitHub or logs.
func extractAndReportTokenUsage(repo, id string) {
	ctx := context.Background()
	extractCtx, extractCancel := context.WithTimeout(ctx, 30*time.Second)
	defer extractCancel()

	usage := extractTokenUsage(extractCtx, repo, id)

	var issueNumber int
	var owner, repoName string

	if config, ok := globalCache.Get(id); ok {
		if usage != nil {
			config.TokenUsage = usage
			globalCache.Update(id, config)
		}
		if req := config.GetRequest(); req != nil {
			if req.GetRepo() != "" {
				parts := strings.Split(req.GetRepo(), "/")
				if len(parts) == 2 {
					owner = parts[0]
					repoName = parts[1]
				}
			}
			if req.GetIdentifier() != nil {
				issueNumber = int(req.GetIdentifier().GetIssueNumber())
			}
		}
	}

	if owner == "" && repo != "" {
		parts := strings.Split(repo, "/")
		if len(parts) == 2 {
			owner = parts[0]
			repoName = parts[1]
		}
	}

	if issueNumber > 0 && owner != "" && repoName != "" {
		client, err := gitHubClientProvider()
		if err == nil && client != nil {
			if commentErr := postTokenUsageReport(ctx, client, owner, repoName, issueNumber, id, usage); commentErr != nil {
				logWithPrefix(repo, "Warning: failed to post token usage report for issue %d: %v", issueNumber, commentErr)
			}
		} else {
			logWithPrefix(repo, "Warning: could not get GitHub client for token usage comment: %v", err)
		}
	} else {
		logWithPrefix(repo, "Token usage for non-issue container %s: Status=%s, TotalTokens=%d, Reason=%s",
			id, usage.GetStatus(), usage.GetTotalTokens(), usage.GetFailureReason())
	}
}

// deleteContainerOnly deletes a devcontainer workspace and removes it from globalCache without extracting token usage.
func deleteContainerOnly(repo, id string) error {
	deleteOut, err := runCommandWithLog(repo, devpodExe, "delete", id)
	if err != nil {
		return fmt.Errorf("%s delete failed: %w (output: %s)", devpodExe, err, string(deleteOut))
	}

	globalCache.Delete(id)
	logWithPrefix(repo, "Successfully deleted devcontainer %s", id)
	return nil
}

func deleteContainer(repo, id string) error {
	extractAndReportTokenUsage(repo, id)
	return deleteContainerOnly(repo, id)
}

type repoPushedAtCacheEntry struct {
	pushedAt  time.Time
	fetchedAt time.Time
}

type repoUpdate struct {
	name     string
	pushedAt time.Time
}

var (
	repoPushedAtCacheMu  sync.RWMutex
	repoPushedAtCache    = make(map[string]repoPushedAtCacheEntry)
	repoPushedAtCacheTTL = 3 * time.Hour
	repoSortNow          = time.Now
)

var fetchRepoPushedAtProvider = func(repo string) (time.Time, error) {
	cmd := exec.Command("gh", "api", fmt.Sprintf("repos/%s", repo), "--jq", ".pushed_at")
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, err
	}
	pushedAtStr := strings.TrimSpace(string(out))
	// Remove quotes if present from jq output
	pushedAtStr = strings.Trim(pushedAtStr, "\"")
	t, err := time.Parse(time.RFC3339, pushedAtStr)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse pushed_at %q: %w", pushedAtStr, err)
	}
	return t, nil
}

func resetRepoPushedAtCache() {
	repoPushedAtCacheMu.Lock()
	defer repoPushedAtCacheMu.Unlock()
	repoPushedAtCache = make(map[string]repoPushedAtCacheEntry)
}

func hasUnstartedRepo(repos []string, running map[string]bool) bool {
	for _, repo := range repos {
		parts := strings.Split(repo, "/")
		id := parts[len(parts)-1]
		if !running[id] {
			return true
		}
	}
	return false
}

func applyRepoUpdatesSort(repos []string, updates []repoUpdate) {
	sort.SliceStable(updates, func(i, j int) bool {
		return updates[i].pushedAt.After(updates[j].pushedAt)
	})
	for i, update := range updates {
		repos[i] = update.name
	}
}

func sortReposFromCache(repos []string) {
	if len(repos) <= 1 {
		return
	}

	updates := make([]repoUpdate, len(repos))
	repoPushedAtCacheMu.RLock()
	for i, repo := range repos {
		updates[i] = repoUpdate{
			name:     repo,
			pushedAt: repoPushedAtCache[repo].pushedAt,
		}
	}
	repoPushedAtCacheMu.RUnlock()

	applyRepoUpdatesSort(repos, updates)
}

func sortReposByLastUpdated(repos []string) {
	if len(repos) <= 1 {
		return
	}

	now := repoSortNow()
	updates := make([]repoUpdate, len(repos))
	var uniqueToFetch []string
	seenToFetch := make(map[string]bool)
	prevEntries := make(map[string]repoPushedAtCacheEntry)

	repoPushedAtCacheMu.RLock()
	for i, repo := range repos {
		entry, ok := repoPushedAtCache[repo]
		updates[i] = repoUpdate{
			name:     repo,
			pushedAt: entry.pushedAt,
		}
		if !ok || now.Sub(entry.fetchedAt) >= repoPushedAtCacheTTL {
			if !seenToFetch[repo] {
				seenToFetch[repo] = true
				uniqueToFetch = append(uniqueToFetch, repo)
				prevEntries[repo] = entry
			}
		}
	}
	repoPushedAtCacheMu.RUnlock()

	if len(uniqueToFetch) == 0 {
		log.Printf("Sorting %d repositories from pushed_at cache...", len(repos))
		applyRepoUpdatesSort(repos, updates)
		return
	}

	log.Printf("Sorting repositories by most recently touched (fetching %d/%d uncached or expired repos)...", len(uniqueToFetch), len(repos))

	type fetchResult struct {
		pushedAt time.Time
		err      error
	}
	results := make(map[string]fetchResult, len(uniqueToFetch))
	var resultsMu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)

	for _, repo := range uniqueToFetch {
		wg.Add(1)
		sem <- struct{}{}
		go func(r string) {
			defer wg.Done()
			defer func() { <-sem }()
			t, err := fetchRepoPushedAtProvider(r)
			if err != nil {
				log.Printf("Warning: failed to fetch pushed_at for %s: %v", r, err)
			}
			resultsMu.Lock()
			results[r] = fetchResult{pushedAt: t, err: err}
			resultsMu.Unlock()
		}(repo)
	}
	wg.Wait()

	repoPushedAtCacheMu.Lock()
	for repo, res := range results {
		if res.err == nil {
			repoPushedAtCache[repo] = repoPushedAtCacheEntry{
				pushedAt:  res.pushedAt,
				fetchedAt: now,
			}
		} else {
			prev := prevEntries[repo]
			repoPushedAtCache[repo] = repoPushedAtCacheEntry{
				pushedAt:  prev.pushedAt,
				fetchedAt: now,
			}
		}
	}
	repoPushedAtCacheMu.Unlock()

	for i, repo := range repos {
		if res, ok := results[repo]; ok && res.err == nil {
			updates[i].pushedAt = res.pushedAt
		}
	}

	applyRepoUpdatesSort(repos, updates)
}

var getConfigDir = func() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("failed to get home directory: %v", err)
	}
	configDir := filepath.Join(homeDir, ".config", "devcontainer-manager")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		log.Fatalf("failed to create config directory: %v", err)
	}
	return configDir
}

func loadTrackedSHAs() map[string]string {
	shaMutex.RLock()
	defer shaMutex.RUnlock()
	return loadTrackedSHAsLocked()
}

func loadTrackedSHAsLocked() map[string]string {
	trackerPath := filepath.Join(getConfigDir(), "tracked_shas.json")
	shas := make(map[string]string)

	bytes, err := os.ReadFile(trackerPath)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("Warning: failed to read tracked SHAs file %s: %v", trackerPath, err)
		}
		return shas
	}

	if err := json.Unmarshal(bytes, &shas); err != nil {
		log.Printf("Warning: failed to unmarshal tracked SHAs from %s: %v", trackerPath, err)
	}
	return shas
}

func saveTrackedSHAs(shas map[string]string) error {
	shaMutex.Lock()
	defer shaMutex.Unlock()
	return saveTrackedSHAsLocked(shas)
}

func saveTrackedSHAsLocked(shas map[string]string) error {
	trackerPath := filepath.Join(getConfigDir(), "tracked_shas.json")
	bytes, err := json.MarshalIndent(shas, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(trackerPath, bytes, 0644)
}

func updateAndSaveRepoSHA(repo string, sha string, trackedSHAs map[string]string) {
	shaMutex.Lock()
	defer shaMutex.Unlock()
	trackedSHAs[repo] = sha
	if err := saveTrackedSHAsLocked(trackedSHAs); err != nil {
		log.Printf("Warning: failed to save tracked SHAs: %v", err)
	}
}

func getTrackedSHA(repo string, trackedSHAs map[string]string) (string, bool) {
	shaMutex.RLock()
	defer shaMutex.RUnlock()
	val, ok := trackedSHAs[repo]
	return val, ok
}

func deleteTrackedSHA(repo string, trackedSHAs map[string]string) {
	shaMutex.Lock()
	defer shaMutex.Unlock()
	delete(trackedSHAs, repo)
}

func stripComments(jsonStr string) string {
	var result strings.Builder
	inString := false
	inLineComment := false
	inBlockComment := false

	runes := []rune(jsonStr)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if inLineComment {
			if r == '\n' || r == '\r' {
				inLineComment = false
				result.WriteRune(r)
			}
			continue
		}
		if inBlockComment {
			if r == '*' && i+1 < len(runes) && runes[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inString {
			if r == '"' {
				escaped := false
				for j := i - 1; j >= 0; j-- {
					if runes[j] == '\\' {
						escaped = !escaped
					} else {
						break
					}
				}
				if !escaped {
					inString = false
				}
			}
			result.WriteRune(r)
			continue
		}

		if r == '"' {
			inString = true
			result.WriteRune(r)
			continue
		}
		if r == '/' && i+1 < len(runes) && runes[i+1] == '/' {
			inLineComment = true
			i++
			continue
		}
		if r == '/' && i+1 < len(runes) && runes[i+1] == '*' {
			inBlockComment = true
			i++
			continue
		}
		result.WriteRune(r)
	}
	return result.String()
}

func cleanJSON(jsonStr string) string {
	cleaned := stripComments(jsonStr)
	reTrailingComma := regexp.MustCompile(`,(\s*[}\]])`)
	cleaned = reTrailingComma.ReplaceAllString(cleaned, "$1")
	return cleaned
}

func extractTokens(cmd string) []string {
	var tokens []string
	var current strings.Builder
	inDoubleQuote := false
	inSingleQuote := false
	escaped := false

	for _, r := range cmd {
		if escaped {
			current.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '"' && !inSingleQuote {
			inDoubleQuote = !inDoubleQuote
			continue
		}
		if r == '\'' && !inDoubleQuote {
			inSingleQuote = !inSingleQuote
			continue
		}
		if (r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == ';' || r == '&' || r == '|') && !inDoubleQuote && !inSingleQuote {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			continue
		}
		current.WriteRune(r)
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}

func isScriptCandidate(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" || strings.HasPrefix(token, "-") {
		return false
	}
	if strings.ContainsAny(token, " \t\n\r") {
		return false
	}
	if strings.HasPrefix(token, "~") || strings.HasPrefix(token, "/") {
		return false
	}
	if strings.Contains(token, "://") {
		return false
	}
	if strings.ContainsAny(token, "$><*?{}[]`;&|()=") {
		return false
	}
	if strings.HasSuffix(token, "/") || strings.HasSuffix(token, "/.") {
		return false
	}
	builtins := map[string]bool{
		"bash": true, "sh": true, "zsh": true, "sudo": true, "apt": true, "go": true,
		"python": true, "python3": true, "pip": true, "npm": true, "yarn": true, "node": true,
		"echo": true, "cat": true, "mkdir": true, "cd": true, "rm": true, "mv": true,
		"cp": true, "chmod": true, "chown": true, "env": true, "export": true, "git": true,
		"make": true, "docker": true, "kubectl": true, "az": true, "gcloud": true, "curl": true,
		"wget": true, "tar": true, "unzip": true, "grep": true, "sed": true, "awk": true,
	}
	if builtins[token] {
		return false
	}
	cleaned := normalizePath(token)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return false
	}
	base := path.Base(cleaned)
	extensions := []string{".sh", ".bash", ".zsh", ".py", ".pl", ".rb", ".js", ".ts"}
	for _, ext := range extensions {
		if strings.HasSuffix(base, ext) && len(base) > len(ext) {
			return true
		}
	}
	return false
}

func isRedirectionOperator(token string) bool {
	if token == "&>" || token == "&>>" {
		return true
	}
	op := strings.TrimLeft(token, "0123456789")
	return op == ">" || op == ">>" || op == "<" || op == ">|"
}

func filterScriptCandidates(tokens []string) []string {
	var candidates []string
	skipNext := false
	for _, token := range tokens {
		if skipNext {
			skipNext = false
			continue
		}
		if isRedirectionOperator(token) {
			skipNext = true
			continue
		}
		if isScriptCandidate(token) {
			candidates = append(candidates, normalizePath(token))
		}
	}
	return candidates
}

func normalizePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "./")
	p = path.Clean(p)
	return p
}

func extractScriptsFromJSON(jsonContent string) []string {
	cleaned := cleanJSON(jsonContent)
	var data map[string]interface{}
	if err := json.Unmarshal([]byte(cleaned), &data); err != nil {
		log.Printf("Warning: failed to parse devcontainer JSON: %v. Falling back to regex.", err)
		return extractScriptsViaRegex(jsonContent)
	}

	scriptKeys := []string{
		"initializeCommand",
		"onCreateCommand",
		"updateContentCommand",
		"postCreateCommand",
		"postStartCommand",
		"postAttachCommand",
	}

	var candidates []string
	for _, key := range scriptKeys {
		val, ok := data[key]
		if !ok {
			continue
		}

		switch v := val.(type) {
		case string:
			candidates = append(candidates, filterScriptCandidates(extractTokens(v))...)
		case []interface{}:
			// Array commands are exec-form argv tokens; do not run extractTokens on
			// elements so inline scripts (e.g. ["bash", "-c", "..."]) are not split.
			items := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok {
					items = append(items, s)
				}
			}
			candidates = append(candidates, filterScriptCandidates(items)...)
		}
	}

	unique := make(map[string]bool)
	var result []string
	for _, c := range candidates {
		if !unique[c] {
			unique[c] = true
			result = append(result, c)
		}
	}
	return result
}

func extractScriptsViaRegex(content string) []string {
	var result []string
	re := regexp.MustCompile(`"([^"]+)"`)
	matches := re.FindAllStringSubmatch(content, -1)
	for _, match := range matches {
		if len(match) > 1 {
			result = append(result, filterScriptCandidates(extractTokens(match[1]))...)
		}
	}

	unique := make(map[string]bool)
	var finalResult []string
	for _, r := range result {
		if !unique[r] {
			unique[r] = true
			finalResult = append(finalResult, r)
		}
	}
	return finalResult
}

// isNotFoundError checks whether a GitHub API error or response indicates an HTTP 404 Not Found.
func isNotFoundError(err error, resp *github.Response) bool {
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return true
	}
	if err == nil {
		return false
	}
	var errResp *github.ErrorResponse
	if errors.As(err, &errResp) && errResp.Response != nil {
		return errResp.Response.StatusCode == http.StatusNotFound
	}
	return false
}

// fetchFileContent retrieves the content and SHA of a repository file, returning an error if retrieval fails.
func fetchFileContent(ctx context.Context, client *github.Client, owner, repo, path string, ref string) (string, string, error) {
	var opts *github.RepositoryContentGetOptions
	if ref != "" {
		opts = &github.RepositoryContentGetOptions{Ref: ref}
	}
	fileContent, _, _, err := client.Repositories.GetContents(ctx, owner, repo, path, opts)
	if err != nil {
		return "", "", err
	}
	if fileContent == nil {
		return "", "", fmt.Errorf("file %s not found or not a regular file", path)
	}
	content, err := fileContent.GetContent()
	if err != nil {
		return "", "", err
	}
	return content, fileContent.GetSHA(), nil
}

// getFileSHA retrieves the SHA of a repository file. If the file does not exist (404), it returns ("", false, nil).
// If a transient API error occurs (e.g. 403 rate limit, 429, 5xx), it returns ("", false, err) to prevent calculating partial composite hashes.
func getFileSHA(ctx context.Context, client *github.Client, owner, repoName, path string, ref string) (string, bool, error) {
	var opts *github.RepositoryContentGetOptions
	if ref != "" {
		opts = &github.RepositoryContentGetOptions{Ref: ref}
	}
	fileContent, _, resp, err := client.Repositories.GetContents(ctx, owner, repoName, path, opts)
	if err != nil {
		if isNotFoundError(err, resp) {
			return "", false, nil
		}
		log.Printf("Warning: failed to get contents for %s/%s at %s: %v", owner, repoName, path, err)
		return "", false, err
	}
	if fileContent == nil {
		return "", false, nil
	}
	return fileContent.GetSHA(), true, nil
}

// getRepoCompositeSHA calculates a composite hash of devcontainer configuration and script dependencies.
// It fails and returns an error if any transient API error occurs during file or script retrieval, ensuring containers are not falsely recreated.
func getRepoCompositeSHA(ctx context.Context, client *github.Client, repo string, ref string) (string, bool, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return "", false, fmt.Errorf("invalid repository format: %s", repo)
	}
	owner, repoName := parts[0], parts[1]

	var devcontainerJSON string
	var devcontainerSHA string
	var found bool

	content, sha, err := fetchFileContent(ctx, client, owner, repoName, ".devcontainer/devcontainer.json", ref)
	if err == nil {
		devcontainerJSON = content
		devcontainerSHA = sha
		found = true
	} else if isNotFoundError(err, nil) {
		content, sha, err = fetchFileContent(ctx, client, owner, repoName, "devcontainer.json", ref)
		if err == nil {
			devcontainerJSON = content
			devcontainerSHA = sha
			found = true
		} else if !isNotFoundError(err, nil) {
			return "", false, fmt.Errorf("failed to fetch devcontainer.json: %w", err)
		}
	} else {
		return "", false, fmt.Errorf("failed to fetch .devcontainer/devcontainer.json: %w", err)
	}

	if !found {
		return "", false, nil
	}

	shaMap := map[string]string{
		"devcontainer.json": devcontainerSHA,
	}

	scripts := extractScriptsFromJSON(devcontainerJSON)
	for _, scriptPath := range scripts {
		sha, ok, err := getFileSHA(ctx, client, owner, repoName, scriptPath, ref)
		if err != nil {
			return "", false, fmt.Errorf("failed to get SHA for script %s: %w", scriptPath, err)
		}
		if ok {
			shaMap[scriptPath] = sha
		} else if !strings.HasPrefix(scriptPath, ".devcontainer/") {
			fallbackPath := path.Join(".devcontainer", scriptPath)
			sha, ok, err := getFileSHA(ctx, client, owner, repoName, fallbackPath, ref)
			if err != nil {
				return "", false, fmt.Errorf("failed to get SHA for fallback script %s: %w", fallbackPath, err)
			}
			if ok {
				shaMap[fallbackPath] = sha
			}
		}
	}

	var keys []string
	for k := range shaMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var partsSHA []string
	for _, k := range keys {
		partsSHA = append(partsSHA, fmt.Sprintf("%s:%s", k, shaMap[k]))
	}

	return strings.Join(partsSHA, "|"), true, nil
}

func recreateContainer(ctx context.Context, repo string, id string, startupCmd string, wg *sync.WaitGroup) error {
	logWithPrefix(repo, "Recreating devcontainer...")
	if err := deleteContainer(repo, id); err != nil {
		logWithPrefix(repo, "Warning: failed to delete container %s before recreating: %v", id, err)
	}

	container := &proto.DevcontainerConfig{
		Id:      id,
		Request: &proto.UpRequest{Repo: fmt.Sprintf("git@github.com:%s", repo), Branch: defaultBranchRef},
		State:   proto.State_DCM_CREATING,
	}
	globalCache.Update(id, container)

	out, err := runCommandWithLog(repo, devpodExe, "up", fmt.Sprintf("git@github.com:%s", repo), "--id", id, "--ide", "none")
	if err != nil {
		container.State = proto.State_DCM_FAILED
		container.ErrorMessage = err.Error()
		globalCache.Update(id, container)
		return fmt.Errorf("%s up failed: %w (output: %s)", devpodExe, err, string(out))
	}

	container.State = proto.State_DCM_READY
	globalCache.Update(id, container)

	logWithPrefix(repo, "Successfully recreated devcontainer")
	renameDockerContainer(id)
	if startupCmd != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := injectStartupCommand(ctx, repo, id, startupCmd, proto.Harness_HARNESS_ANTIGRAVITY); err != nil {
				logWithPrefix(repo, "ERROR: Failed to inject startup command for container %s: %v", id, err)
			}
		}()
	}
	return nil
}

func recreateIssueContainer(ctx context.Context, owner, repoName, branchName, containerID, startupCmd string, isEurorack bool, hwProbe eurorack.HardwareProbe, wg *sync.WaitGroup) error {
	repo := fmt.Sprintf("%s/%s", owner, repoName)
	logWithPrefix(repo, "Recreating devcontainer for issue container %s on branch %s...", containerID, branchName)

	if isEurorack {
		if hwProbe == nil {
			hwProbe = eurorackHardwareProbeProvider(&config{})
		}
		if hwProbe == nil {
			return fmt.Errorf("eurorack hardware probe is nil")
		}
		if _, err := hwProbe.WaitForUSBMIDIOut(ctx); err != nil {
			return fmt.Errorf("eurorack USB MIDI output not ready before recreate: %w", err)
		}
		if _, err := hwProbe.CheckAudioInput(ctx); err != nil {
			return fmt.Errorf("eurorack audio input unavailable before recreate: %w", err)
		}
	}

	if err := deleteContainer(repo, containerID); err != nil {
		logWithPrefix(repo, "Warning: failed to delete container %s before recreating: %v", containerID, err)
	}
	repoURL := fmt.Sprintf("git@github.com:%s/%s@%s", owner, repoName, branchName)

	var issueNum int32
	if idx := strings.LastIndex(containerID, "-"); idx != -1 {
		if val, err := strconv.ParseInt(containerID[idx+1:], 10, 32); err == nil {
			issueNum = int32(val)
		}
	}
	var identifier *proto.Identifier
	if issueNum > 0 {
		identifier = &proto.Identifier{
			Id: &proto.Identifier_IssueNumber{IssueNumber: issueNum},
		}
	}
	container := &proto.DevcontainerConfig{
		Id:         containerID,
		Request:    &proto.UpRequest{Repo: repoURL, Branch: branchName, Identifier: identifier},
		State:      proto.State_DCM_CREATING,
		IsEurorack: isEurorack,
	}
	globalCache.Update(containerID, container)

	// Use --recreate to ensure we pull the freshest version of the container from head, avoiding stale caches.
	var (
		out []byte
		err error
	)
	if isEurorack {
		out, err = runEurorackDevpodUp(repo, repoURL, containerID)
	} else {
		out, err = runCommandWithLog(repo, devpodExe, "up", repoURL, "--id", containerID, "--ide", "none", "--recreate")
	}
	if err != nil {
		globalCache.Update(containerID, &proto.DevcontainerConfig{
			Id:           containerID,
			Request:      container.Request,
			State:        proto.State_DCM_FAILED,
			ErrorMessage: err.Error(),
			IsEurorack:   isEurorack,
		})
		return fmt.Errorf("%s up failed: %w (output: %s)", devpodExe, err, string(out))
	}

	globalCache.Update(containerID, &proto.DevcontainerConfig{
		Id:         containerID,
		Request:    container.Request,
		State:      proto.State_DCM_READY,
		IsEurorack: isEurorack,
	})

	logWithPrefix(repo, "Successfully recreated devcontainer for issue container %s", containerID)
	renameDockerContainer(containerID)

	cmdToInject := startupCmd
	if cmdToInject == "" {
		parsedIssueNum := int(issueNum)
		if parsedIssueNum > 0 {
			if isEurorack {
				cmdToInject = eurorackStartupCommand(parsedIssueNum)
			} else {
				cmdToInject = fmt.Sprintf(`agy --dangerously-skip-permissions --prompt-interactive "Take a look at the status of issue #%d - if the issue matches any of the labels in the issues.md file, follow the referenced workflow immediately. Otherwise, if there's associated information in the issues.md file, follow those instructions and begin work immediately. Otherwise just suggest a path forward for the issue - do not undertake any implementation work"`, parsedIssueNum)
			}
		} else {
			cmdToInject = defaultIssueStartupCommand
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := injectStartupCommand(ctx, repo, containerID, cmdToInject, proto.Harness_HARNESS_ANTIGRAVITY); err != nil {
			logWithPrefix(repo, "ERROR: Failed to inject startup command for container %s: %v", containerID, err)
		}
	}()
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// injectStartupCommand polls a devcontainer tmux session for readiness and injects the specified startup command into tmux.
// If harness is HARNESS_PI, it checks if `pi` is installed via `command -v pi` and executes the pi.dev installation script if missing.
// All injected prompt strings and commands are safely quoted using shellQuote to sanitize metacharacters and prevent shell command injection.
func injectStartupCommand(ctx context.Context, repo string, id string, startupCmd string, harness proto.Harness) error {
	if startupCmd == "" {
		return nil
	}
	logWithPrefix(repo, "Starting tmux readiness polling for container %s", id)

	ticker := time.NewTicker(pollingInterval)
	defer ticker.Stop()

	timeout := time.After(pollingTimeout)

	for {
		select {
		case <-ctx.Done():
			logWithPrefix(repo, "Context cancelled while waiting for container %s", id)
			return fmt.Errorf("context cancelled while waiting for container %s", id)
		case <-timeout:
			logWithPrefix(repo, "Timeout reached waiting for container %s tmux session to be ready", id)
			return fmt.Errorf("timeout reached waiting for container %s tmux session to be ready", id)
		case <-ticker.C:
			out, err := runCommandWithLog(repo, devpodExe, "ssh", id, "--command", fmt.Sprintf("tmux has-session -t %s", id))
			sessionName := id
			if err != nil {
				// Fallback to base name if it is an issue container
				lastIdx := strings.LastIndex(id, "-")
				if lastIdx != -1 {
					if _, errNum := strconv.Atoi(id[lastIdx+1:]); errNum == nil {
						baseID := id[:lastIdx]
						fallbackOut, fallbackErr := runCommandWithLog(repo, devpodExe, "ssh", id, "--command", fmt.Sprintf("tmux has-session -t %s", baseID))
						if fallbackErr == nil {
							err = nil
							sessionName = baseID
							out = fallbackOut
						}
					}
				}
			}

			if err == nil {
				logWithPrefix(repo, "Container %s tmux session %q is ready.", id, sessionName)

				if harness == proto.Harness_HARNESS_PI {
					logWithPrefix(repo, "Checking if pi is installed in container %s...", id)
					_, checkErr := runCommandWithLog(repo, devpodExe, "ssh", id, "--command", "command -v pi")
					if checkErr != nil {
						logWithPrefix(repo, "pi missing in container %s. Running installation script (pi.dev)...", id)
						installOut, installErr := runCommandWithLog(repo, devpodExe, "ssh", id, "--command", "curl -fsSL https://pi.dev | sh")
						if installErr != nil {
							logWithPrefix(repo, "Failed to install pi in container %s: %v (output: %s)", id, installErr, string(installOut))
							return fmt.Errorf("failed to install pi: %w (output: %s)", installErr, string(installOut))
						}
					}
				}

				logWithPrefix(repo, "Injecting startup command...")
				injectOut, injectErr := runCommandWithLog(repo, devpodExe, "ssh", id, "--command", fmt.Sprintf("tmux send-keys -t %s %s C-m", sessionName, shellQuote(startupCmd)))
				if injectErr != nil {
					logWithPrefix(repo, "Failed to inject startup command for %s: %v (output: %s)", id, injectErr, string(injectOut))
					return fmt.Errorf("failed to inject startup command: %w (output: %s)", injectErr, string(injectOut))
				}
				logWithPrefix(repo, "Successfully injected startup command for %s", id)
				return nil
			}
			logWithPrefix(repo, "Polling container %s: tmux session not ready yet: %v (output: %s)", id, err, strings.TrimSpace(string(out)))
		}
	}
}

func deriveFeatureSlug(title string) (string, error) {
	title = strings.ToLower(title)
	var sb strings.Builder
	for _, r := range title {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		} else {
			sb.WriteRune(' ')
		}
	}

	words := strings.Fields(sb.String())
	var filtered []string
	stopWords := map[string]bool{
		"the": true, "a": true, "an": true, "to": true, "of": true,
		"in": true, "for": true, "on": true, "with": true, "and": true,
		"is": true, "it": true, "use": true, "add": true, "fix": true,
	}
	for _, w := range words {
		if !stopWords[w] {
			filtered = append(filtered, w)
		}
	}

	if len(filtered) == 0 {
		filtered = words
	}

	if len(filtered) > 3 {
		filtered = filtered[:3]
	}

	for len(filtered) < 3 {
		filtered = append(filtered, "feature")
	}

	return strings.Join(filtered, "_"), nil
}

func ensureIssueBranchExists(ctx context.Context, client *github.Client, owner, repoName, branchName string) error {
	refName := "heads/" + branchName
	_, resp, err := client.Git.GetRef(ctx, owner, repoName, refName)
	if err == nil {
		return nil
	}

	if resp == nil || resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("failed to check if branch %s exists: %w", branchName, err)
	}

	// 1. Retrieve the default branch name dynamically
	repo, _, err := client.Repositories.Get(ctx, owner, repoName)
	if err != nil {
		return fmt.Errorf("failed to get repository info: %w", err)
	}
	defaultBranch := repo.GetDefaultBranch()
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	// 2. Fetch the latest commit SHA of the default branch
	defaultRefName := "heads/" + defaultBranch
	defaultRef, _, err := client.Git.GetRef(ctx, owner, repoName, defaultRefName)
	if err != nil {
		return fmt.Errorf("failed to get default branch ref %s: %w", defaultBranch, err)
	}
	latestSHA := defaultRef.GetObject().GetSHA()
	if latestSHA == "" {
		return fmt.Errorf("failed to get commit SHA for default branch %s", defaultBranch)
	}

	// 3. Create the new branch reference
	targetRef := "refs/heads/" + branchName
	ref := &github.Reference{
		Ref:    github.String(targetRef),
		Object: &github.GitObject{SHA: github.String(latestSHA)},
	}
	_, _, err = client.Git.CreateRef(ctx, owner, repoName, ref)
	if err != nil {
		return fmt.Errorf("failed to create branch ref: %w", err)
	}

	return nil
}

func adjustIssueLabels(ctx context.Context, client *github.Client, owner, repo string, issueNumber int, addLabel string, removeLabels []string, reason string) {
	if client == nil {
		return
	}
	log.Printf("Adjusting labels for issue #%d in %s/%s: add='%s', remove=%v (reason: %s)", issueNumber, owner, repo, addLabel, removeLabels, reason)
	// Fetch the issue first to get current labels and avoid redundant API calls
	issue, _, err := getIssueWithRetry(ctx, client, owner, repo, issueNumber)
	if err != nil {
		log.Printf("Warning: failed to fetch issue %d in %s/%s for label adjustment: %v", issueNumber, owner, repo, err)
		return
	}

	hasAddLabel := false
	var existingRemoveLabels []string
	for _, l := range issue.Labels {
		name := l.GetName()
		if name == addLabel {
			hasAddLabel = true
		}
		for _, r := range removeLabels {
			if name == r {
				existingRemoveLabels = append(existingRemoveLabels, name)
			}
		}
	}

	// Remove labels that shouldn't be there
	for _, r := range existingRemoveLabels {
		log.Printf("Removing label '%s' from issue #%d in %s/%s (reason: %s)", r, issueNumber, owner, repo, reason)
		_, err := client.Issues.RemoveLabelForIssue(ctx, owner, repo, issueNumber, r)
		if err != nil {
			log.Printf("Warning: failed to remove label %s from issue %d in %s/%s: %v", r, issueNumber, owner, repo, err)
		}
	}

	// Add the new label if not present
	if !hasAddLabel && addLabel != "" {
		log.Printf("Adding label '%s' to issue #%d in %s/%s (reason: %s)", addLabel, issueNumber, owner, repo, reason)
		_, _, err := client.Issues.AddLabelsToIssue(ctx, owner, repo, issueNumber, []string{addLabel})
		if err != nil {
			log.Printf("Warning: failed to add label %s to issue %d in %s/%s: %v", addLabel, issueNumber, owner, repo, err)
		}
	}
}

func renameDockerContainer(workspaceID string) {
	log.Printf("Attempting to rename docker container to %s...", workspaceID)

	workspaces, err := listDevpodWorkspaces()
	if err != nil {
		log.Printf("Error fetching devpod workspaces: %v", err)
		return
	}

	var targetUid string
	for _, w := range workspaces {
		if w.ID == workspaceID {
			targetUid = w.UID
			break
		}
	}

	if targetUid == "" {
		log.Printf("Could not find devpod workspace uid for %s", workspaceID)
		return
	}

	out, err := commandRunner("docker", "ps", "--format", "{{.ID}}|{{.Names}}|{{.Labels}}")
	if err != nil {
		log.Printf("Error running docker ps: %v", err)
		return
	}

	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var targetID, currentName string

	for _, line := range lines {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) >= 3 {
			id, name, labels := parts[0], parts[1], parts[2]
			if strings.Contains(labels, fmt.Sprintf("dev.containers.id=%s", targetUid)) {
				targetID, currentName = id, name
				break
			}
		}
	}

	if targetID != "" {
		if currentName == workspaceID {
			log.Printf("Container %s is already named %s", targetID, workspaceID)
			return
		}

		log.Printf("Renaming container %s (currently %s) to %s", targetID, currentName, workspaceID)
		if _, err := commandRunner("docker", "rename", targetID, workspaceID); err != nil {
			log.Printf("Failed to rename container: %v", err)
		} else {
			log.Printf("Successfully renamed container to %s", workspaceID)
		}
	} else {
		log.Printf("Could not identify which docker container corresponds to devpod uid %s for %s", targetUid, workspaceID)
	}
}

// reportStartupFailure reports startup failure logs back to GitHub issues.
// It first attempts to write to the target repository using createIssueWithDeduplication,
// and falls back to writing to brotherlogic/devcontainer-manager if it encounters a permission error.
func reportStartupFailure(ctx context.Context, client *github.Client, owner, repo, branch string, originalIssueNum int, startupErr error, outputLog string) {
	if client == nil {
		return
	}

	err := createIssueWithDeduplication(ctx, client, owner, repo, owner, repo, branch, originalIssueNum, startupErr, outputLog)
	if err != nil {
		isPermissionError := false
		var errResponse *github.ErrorResponse
		if errors.As(err, &errResponse) && errResponse.Response != nil {
			if errResponse.Response.StatusCode == http.StatusForbidden || errResponse.Response.StatusCode == http.StatusNotFound {
				isPermissionError = true
			}
		}

		if isPermissionError {
			fallbackErr := createIssueWithDeduplication(ctx, client, "brotherlogic", "devcontainer-manager", owner, repo, branch, originalIssueNum, startupErr, outputLog)
			if fallbackErr != nil {
				log.Printf("Warning: failed to create startup failure issue in fallback repository brotherlogic/devcontainer-manager: %v", fallbackErr)
			}
		} else {
			log.Printf("Warning: failed to create startup failure issue in %s/%s: %v", owner, repo, err)
		}
	}
}

func createIssueWithDeduplication(ctx context.Context, client *github.Client, destOwner, destRepo, targetOwner, targetRepo, branch string, originalIssueNum int, startupErr error, outputLog string) error {
	if client == nil {
		return fmt.Errorf("github client is nil")
	}

	issues, err := listOpenIssuesProvider(ctx, client, destOwner, destRepo)
	if err != nil {
		return fmt.Errorf("failed to list open issues: %w", err)
	}

	for _, issue := range issues {
		if issue.GetTitle() == "Issue Container Startup Failed" {
			if destRepo == "devcontainer-manager" {
				targetRef := fmt.Sprintf("**Target Repository:** %s/%s", targetOwner, targetRepo)
				if strings.Contains(issue.GetBody(), targetRef) {
					log.Printf("An open issue 'Issue Container Startup Failed' for %s/%s already exists in %s/%s. Skipping creation.", targetOwner, targetRepo, destOwner, destRepo)
					return nil
				}
			} else {
				log.Printf("An open issue 'Issue Container Startup Failed' already exists in %s/%s. Skipping creation.", destOwner, destRepo)
				return nil
			}
		}
	}

	const (
		GitHubIssueBodyLimit = 65000
		TruncMsg             = "[logs truncated due to size limit] ...\n"
	)

	if len(outputLog) > GitHubIssueBodyLimit {
		outputLog = TruncMsg + outputLog[:GitHubIssueBodyLimit-len(TruncMsg)]
	}

	var bodyBuilder strings.Builder
	bodyBuilder.WriteString("### Devcontainer Startup Failure Report\n\n")
	bodyBuilder.WriteString(fmt.Sprintf("* **Target Repository:** %s/%s\n", targetOwner, targetRepo))
	bodyBuilder.WriteString(fmt.Sprintf("* **Branch:** `%s`\n", branch))
	bodyBuilder.WriteString(fmt.Sprintf("* **Original Issue:** #%d\n\n", originalIssueNum))
	bodyBuilder.WriteString("#### Startup Log / Error Message\n")
	bodyBuilder.WriteString("```\n")
	if startupErr != nil {
		bodyBuilder.WriteString(fmt.Sprintf("Error: %v\n", startupErr))
	}
	if outputLog != "" {
		bodyBuilder.WriteString(outputLog)
		bodyBuilder.WriteString("\n")
	}
	bodyBuilder.WriteString("```\n")

	bodyStr := bodyBuilder.String()

	req := &github.IssueRequest{
		Title:  github.String("Issue Container Startup Failed"),
		Body:   github.String(bodyStr),
		Labels: &[]string{"seraphine-bug"},
	}

	_, _, err = client.Issues.Create(ctx, destOwner, destRepo, req)
	if err != nil {
		return fmt.Errorf("failed to create issue: %w", err)
	}

	return nil
}

const (
	eurorackFailureRepoOwner    = "brotherlogic"
	eurorackFailureRepoName     = "eurorack"
	eurorackPowerOnFailedTitle  = "Eurorack Power-On Failed"
	eurorackPowerOffFailedTitle = "Eurorack Power-Off Failed"
)

// reportEurorackFailure reports Eurorack power-on/power-off failures to brotherlogic/eurorack,
// falling back to brotherlogic/devcontainer-manager on HTTP 403/404.
func reportEurorackFailure(ctx context.Context, client *github.Client, title, triggerOwner, triggerRepo string, triggerIssueNum int, err error, details string) {
	if client == nil {
		return
	}

	createErr := createEurorackFailureIssueWithDeduplication(ctx, client, eurorackFailureRepoOwner, eurorackFailureRepoName, title, triggerOwner, triggerRepo, triggerIssueNum, err, details)
	if createErr != nil {
		isPermissionError := false
		var errResponse *github.ErrorResponse
		if errors.As(createErr, &errResponse) && errResponse.Response != nil {
			if errResponse.Response.StatusCode == http.StatusForbidden || errResponse.Response.StatusCode == http.StatusNotFound {
				isPermissionError = true
			}
		}

		if isPermissionError {
			fallbackErr := createEurorackFailureIssueWithDeduplication(ctx, client, "brotherlogic", "devcontainer-manager", title, triggerOwner, triggerRepo, triggerIssueNum, err, details)
			if fallbackErr != nil {
				log.Printf("Warning: failed to create Eurorack failure issue %q in fallback repository brotherlogic/devcontainer-manager: %v", title, fallbackErr)
			}
		} else {
			log.Printf("Warning: failed to create Eurorack failure issue %q in %s/%s: %v", title, eurorackFailureRepoOwner, eurorackFailureRepoName, createErr)
		}
	}
}

func isTriggerRefIdentChar(b byte) bool {
	return (b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		b == '_' || b == '-'
}

func containsTriggerRef(body, triggerRef string) bool {
	if triggerRef == "" {
		return true
	}
	checkPrev := triggerRef[0] != '#'
	for start := 0; start < len(body); {
		idx := strings.Index(body[start:], triggerRef)
		if idx < 0 {
			return false
		}
		absStart := start + idx
		absEnd := absStart + len(triggerRef)
		prevOK := !checkPrev || absStart == 0 || (!isTriggerRefIdentChar(body[absStart-1]) && body[absStart-1] != '/')
		nextOK := absEnd == len(body) || !isTriggerRefIdentChar(body[absEnd])
		if prevOK && nextOK {
			return true
		}
		start = absStart + 1
	}
	return false
}

func createEurorackFailureIssueWithDeduplication(ctx context.Context, client *github.Client, destOwner, destRepo, title, triggerOwner, triggerRepo string, triggerIssueNum int, failureErr error, details string) error {
	if client == nil {
		return fmt.Errorf("github client is nil")
	}

	issues, err := listAllOpenIssuesProvider(ctx, client, destOwner, destRepo)
	if err != nil {
		return fmt.Errorf("failed to list open issues: %w", err)
	}

	var triggerRef string
	switch {
	case triggerOwner != "" && triggerRepo != "" && triggerIssueNum > 0:
		triggerRef = fmt.Sprintf("%s/%s#%d", triggerOwner, triggerRepo, triggerIssueNum)
	case triggerOwner != "" && triggerRepo != "":
		triggerRef = fmt.Sprintf("%s/%s", triggerOwner, triggerRepo)
	case triggerRepo != "" && triggerIssueNum > 0:
		triggerRef = fmt.Sprintf("%s#%d", triggerRepo, triggerIssueNum)
	case triggerIssueNum > 0:
		triggerRef = fmt.Sprintf("#%d", triggerIssueNum)
	}

	for _, issue := range issues {
		if issue.GetTitle() != title {
			continue
		}
		if title == eurorackPowerOffFailedTitle {
			log.Printf("An open issue %q already exists in %s/%s. Skipping creation.", title, destOwner, destRepo)
			return nil
		}
		if containsTriggerRef(issue.GetBody(), triggerRef) {
			log.Printf("An open issue %q for %s already exists in %s/%s. Skipping creation.", title, triggerRef, destOwner, destRepo)
			return nil
		}
	}

	const (
		GitHubIssueBodyLimit = 65000
		TruncMsg             = "[logs truncated due to size limit] ...\n"
	)

	if len(details) > GitHubIssueBodyLimit {
		details = TruncMsg + details[:GitHubIssueBodyLimit-len(TruncMsg)]
	}

	var containerID string
	if triggerRepo != "" && triggerIssueNum > 0 {
		containerID = fmt.Sprintf("%s-%d", triggerRepo, triggerIssueNum)
	}

	var bodyBuilder strings.Builder
	switch title {
	case eurorackPowerOnFailedTitle:
		bodyBuilder.WriteString("### Eurorack Power-On Failure Report\n\n")
		if triggerRef != "" {
			bodyBuilder.WriteString(fmt.Sprintf("* **Triggering Issue:** %s\n", triggerRef))
		}
		bodyBuilder.WriteString("* **Failure Stage:** Power-On / USB MIDI Readiness\n\n")
		bodyBuilder.WriteString("#### Diagnostics\n")
	case eurorackPowerOffFailedTitle:
		bodyBuilder.WriteString("### Eurorack Power-Off Failure Alert\n\n")
		bodyBuilder.WriteString("> **Warning:** Home Assistant failed to turn off the Eurorack switch during healthy teardown. **The physical Eurorack may still be powered on** and should be checked manually.\n\n")
		if containerID != "" {
			bodyBuilder.WriteString(fmt.Sprintf("* **Container ID:** `%s`\n", containerID))
		}
		if triggerRef != "" {
			bodyBuilder.WriteString(fmt.Sprintf("* **Triggering Issue:** %s\n", triggerRef))
		}
		bodyBuilder.WriteString("\n#### Home Assistant Error / Diagnostics\n")
	default:
		bodyBuilder.WriteString(fmt.Sprintf("### %s\n\n", title))
		if triggerRef != "" {
			bodyBuilder.WriteString(fmt.Sprintf("* **Triggering Issue:** %s\n", triggerRef))
		}
		bodyBuilder.WriteString("\n#### Error / Diagnostics\n")
	}

	bodyBuilder.WriteString("```\n")
	if failureErr != nil {
		bodyBuilder.WriteString(fmt.Sprintf("Error: %v\n", failureErr))
	}
	if details != "" {
		bodyBuilder.WriteString(details)
		bodyBuilder.WriteString("\n")
	}
	bodyBuilder.WriteString("```\n")

	req := &github.IssueRequest{
		Title:  github.String(title),
		Body:   github.String(bodyBuilder.String()),
		Labels: &[]string{"seraphine-bug"},
	}

	_, _, err = client.Issues.Create(ctx, destOwner, destRepo, req)
	if err != nil {
		return fmt.Errorf("failed to create issue: %w", err)
	}

	return nil
}

func logWithPrefix(repo string, format string, args ...interface{}) {
	prefix := fmt.Sprintf("[%s] ", repo)
	log.Printf(prefix+format, args...)
}

func runCommandWithLog(repo string, name string, args ...string) ([]byte, error) {
	out, err := runDevpodCommand(name, args...)
	if len(out) > 0 {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(line) != "" {
				logWithPrefix(repo, "%s", line)
			}
		}
	}
	return out, err
}

func runCommandWithLogEnv(repo string, extraEnv []string, name string, args ...string) ([]byte, error) {
	out, err := runDevpodCommandWithEnv(extraEnv, name, args...)
	if len(out) > 0 {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(line) != "" {
				logWithPrefix(repo, "%s", line)
			}
		}
	}
	return out, err
}

func getRepoForID(id string, projectRepoMap map[string]string) string {
	lastIdx := strings.LastIndex(id, "-")
	projectID := id
	if lastIdx != -1 {
		projectID = id[:lastIdx]
	}
	if repo, ok := projectRepoMap[projectID]; ok {
		return repo
	}
	return id
}

func getIssueWithRetry(ctx context.Context, client *github.Client, owner, repo string, issueNumber int) (*github.Issue, *github.Response, error) {
	var issue *github.Issue
	var resp *github.Response
	err := withGitHubRetry(ctx, func() (*github.Response, error) {
		var callErr error
		issue, resp, callErr = client.Issues.Get(ctx, owner, repo, issueNumber)
		return resp, callErr
	})
	return issue, resp, err
}

func withGitHubRetry(ctx context.Context, f func() (*github.Response, error)) error {
	backoff := 100 * time.Millisecond
	maxBackoff := 10 * time.Second
	maxRetries := 5

	for i := 0; i < maxRetries; i++ {
		resp, err := f()
		if err == nil {
			return nil
		}

		isRateLimit := false
		if resp != nil && resp.Response != nil {
			status := resp.Response.StatusCode
			if status == http.StatusForbidden || status == http.StatusTooManyRequests {
				isRateLimit = true
			}
		}

		if _, ok := err.(*github.RateLimitError); ok {
			isRateLimit = true
		}
		if _, ok := err.(*github.AbuseRateLimitError); ok {
			isRateLimit = true
		}

		if !isRateLimit {
			return err
		}

		log.Printf("GitHub API rate limit encountered (attempt %d/%d). Retrying in %v...", i+1, maxRetries, backoff)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}

	_, err := f()
	return err
}

func postLatencyComment(ctx context.Context, client *github.Client, owner, repo string, issueNum int, createdAt time.Time) error {
	latency := time.Since(createdAt)

	comments, _, err := client.Issues.ListComments(ctx, owner, repo, issueNum, nil)
	if err != nil {
		log.Printf("Error listing comments for issue %d: %v", issueNum, err)
		return err
	}

	for _, comment := range comments {
		if comment.Body != nil && strings.Contains(*comment.Body, "devcontainer-startup-latency") {
			return nil
		}
	}

	body := fmt.Sprintf("devcontainer-startup-latency: %v", latency)
	newComment := &github.IssueComment{Body: &body}
	_, _, err = client.Issues.CreateComment(ctx, owner, repo, issueNum, newComment)
	if err != nil {
		log.Printf("Error creating comment for issue %d: %v", issueNum, err)
		return err
	}

	log.Printf("Logged metric devcontainer-startup-latency for issue %d: %v", issueNum, latency)
	return nil
}

func runDockerPrune() {
	pruneCmds := [][]string{
		{"container", "prune", "-f"},
		{"image", "prune", "-af"},
		{"builder", "prune", "-f"},
	}

	for _, args := range pruneCmds {
		out, err := commandRunner("docker", args...)
		if err != nil {
			log.Printf("Warning: docker %s failed: %v. Output: %s", strings.Join(args, " "), err, string(out))
		} else {
			log.Printf("Successfully executed docker %s: %s", strings.Join(args, " "), string(out))
		}
	}
}

var diskUsageRegexp = regexp.MustCompile(`(\d+)%`)

// parseDiskUsage parses the output of `df -h /` and extracts the disk usage percentage integer.
func parseDiskUsage(output string) (int, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) == 0 || (len(lines) == 1 && lines[0] == "") {
		return 0, fmt.Errorf("empty df output")
	}

	for _, line := range lines {
		matches := diskUsageRegexp.FindStringSubmatch(line)
		if len(matches) > 1 {
			val, err := strconv.Atoi(matches[1])
			if err == nil {
				return val, nil
			}
		}
	}

	return 0, fmt.Errorf("could not parse disk usage percentage from output: %q", output)
}

// isDiskUsageAboveThreshold returns true if the parsed usage percentage strictly exceeds the given threshold percentage.
func isDiskUsageAboveThreshold(usagePercent int, threshold int) bool {
	return usagePercent > threshold
}

const defaultDiskUsageThreshold = 85
const defaultAlertRepository = "brotherlogic/devcontainer-manager"
const highDiskUsageTitlePrefix = "High Disk Usage Alert"

// hasOpenHighDiskUsageIssue checks if there is already an open issue for high disk usage on defaultAlertRepository.
func hasOpenHighDiskUsageIssue() (bool, error) {
	out, err := commandRunner("gh", "issue", "list", "-R", defaultAlertRepository, "--state", "open", "--json", "number,title")
	if err != nil {
		return false, fmt.Errorf("failed to list open issues: %w", err)
	}

	var issues []struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
	}
	if err := json.Unmarshal(out, &issues); err != nil {
		return false, fmt.Errorf("failed to unmarshal issues: %w", err)
	}

	for _, issue := range issues {
		if strings.Contains(issue.Title, highDiskUsageTitlePrefix) {
			return true, nil
		}
	}
	return false, nil
}

// createHighDiskUsageIssue creates a GitHub issue on brotherlogic/devcontainer-manager with disk status details when usagePercent strictly exceeds the 85% threshold (> 85%) and no open high disk usage issue already exists.
func createHighDiskUsageIssue(usagePercent int, diskDetails string) error {
	if !isDiskUsageAboveThreshold(usagePercent, defaultDiskUsageThreshold) {
		return nil
	}

	hasOpen, err := hasOpenHighDiskUsageIssue()
	if err != nil {
		return fmt.Errorf("failed to check for existing open high disk usage issues: %w", err)
	}
	if hasOpen {
		log.Printf("High disk usage alert issue already open, skipping creation")
		return nil
	}

	title := fmt.Sprintf("High Disk Usage Alert: %d%%", usagePercent)
	body := fmt.Sprintf("Disk usage has exceeded the 85%% threshold.\n\nCurrent disk usage: %d%%\n\nDisk Details:\n```\n%s\n```", usagePercent, diskDetails)

	out, err := commandRunner("gh", "issue", "create", "-R", defaultAlertRepository, "--title", title, "--body", body)
	if err != nil {
		log.Printf("Failed to create high disk usage alert issue: %v", err)
		return fmt.Errorf("failed to create high disk usage issue: %w", err)
	}

	log.Printf("Successfully created high disk usage alert issue: %s", strings.TrimSpace(string(out)))
	return nil
}

// runPeriodicDiskCleanup executes docker prune routines, checks host disk usage via df -h /,
// and files a GitHub issue if disk usage exceeds 85%.
func runPeriodicDiskCleanup() {
	log.Printf("Running periodic disk cleanup routine...")
	runDockerPrune()

	out, err := commandRunner("df", "-h", "/")
	if err != nil {
		log.Printf("Warning: df -h / check failed: %v", err)
		return
	}

	diskDetails := string(out)
	usagePercent, err := parseDiskUsage(diskDetails)
	if err != nil {
		log.Printf("Warning: failed to parse disk usage output: %v", err)
		return
	}

	if err := createHighDiskUsageIssue(usagePercent, diskDetails); err != nil {
		log.Printf("Warning: failed to create high disk usage issue: %v", err)
	}
}

// startPeriodicDiskCleanup executes runPeriodicDiskCleanup on a periodic interval until ctx is canceled.
func startPeriodicDiskCleanup(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	runPeriodicDiskCleanup()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPeriodicDiskCleanup()
		}
	}
}





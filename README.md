# Devcontainer Manager

**Devcontainer Manager (DCM)** is a daemon written in Go designed to automatically manage, run, and sync [DevPod](https://devpod.sh/) devcontainers on a Linux environment. It continuously monitors remote Git repository templates and coordinates the lifecycle of active workspaces, handling configurations, port mapping, and GitHub-integrated issue environments.

---

## 🚀 Key Capabilities

*   **Continuous Synchronization:** Detects configuration changes in remote templates and aligns local devcontainers by rebuilding or cleaning them up.
*   **Startup Failure Recovery:** Automatically deletes devcontainers if they fail to start properly, allowing them to be cleanly re-provisioned from head on the next cycle.
*   **Fresh Issue Containers:** Forces devpod to recreate issue containers to always pull the freshest container config from head, bypassing the local cache.
*   **GitHub Issue Devcontainers:** Automatically provisions dedicated devcontainers for open issues containing `seraphine` labels, querying both issue metadata and bodies to deduplicate container reports, and handling state labels (`container-creating`, `container-ready`, `container-failed`, `container-asleep`) dynamically with explicit logging of adjustment reasons. Filters issue listings to only include assigned issues (`--assignee "*"`) and increases the fetch limit to 300 so high-churn unassigned alerts do not push actionable issues out of view.
*   **Container Prioritization:** Dynamically orders container startup operations, prioritizing repositories that have been most recently updated (pushed) on GitHub. Caches `pushed_at` metadata in memory (3-hour TTL) and skips refreshes when all base devcontainers are already running.
*   **Deterministic Caching & Resilient Sync:** Minimizes rebuild times by storing composite SHAs of configurations and script dependencies in a state cache. Distinguishes 404 Not Found from transient GitHub API errors (e.g. 403 rate limits, 429s, 5xx errors) to prevent calculating partial hashes and triggering false container recreations. Strictly filters extracted script candidates to relative repository script files (ignoring home/absolute paths, shell variables, multi-word quoted commands, and redirection targets) to avoid wasted 404 GitHub API requests.
*   **Deterministic Branch Slugs:** Generates consistent, 3-word branch names from issue titles locally without relying on external APIs, preventing provisioning failures caused by network timeouts or empty LLM outputs.
*   **Automatic SSH Mapping:** Assigns unique SSH ports to workspaces, facilitating reverse-proxy routing via systems like `dcrouter`.
*   **Startup Command Injection:** Polls containers via SSH until they are ready, then automatically injects execution commands into the container's active tmux session.
*   **Robust Command Timeouts:** Prevents standard output pipe leaks from background tasks from deadlocking the issue provisioning loops.
*   **Robust Observability & Prefixed Logging:** Prepends all log messages and command outputs with a `[owner/repo]` prefix for concurrent readability. Reports startup failure logs back to GitHub issues, automatically falling back to the `devcontainer-manager` repository if permission errors (e.g. 403 or 404) are encountered.
*   **GitHub API Rate Limit Retries:** Wraps GitHub API calls in a retry handler that performs exponential backoff when encountering rate limit responses (HTTP 403 or 429).
*   **Latency Metric Tracking:** Automatically calculates and logs startup latency metrics for GitHub issues by recording `devcontainer-startup-latency` to GitHub comments after successful container provisioning. Includes robust test cases to verify error handling and prevent duplicate postings.
*   **Harness Support (Antigravity & Pi):** Supports both `HARNESS_ANTIGRAVITY` and `HARNESS_PI`. For `HARNESS_PI`, checks if `pi` is installed inside the devcontainer (`command -v pi`), automatically runs the `pi.dev` installation script if missing, injects `pi --prompt '<prompt>'` into tmux, and transitions state to `DCM_FAILED`, updates issue labels to `container-failed`, reports startup failure, and cleans up the container if installation or execution fails.
*   **Manual Container Provisioning:** Processes manually-triggered container start requests (transitioning them from `DCM_RECEIVED` to `DCM_CREATING` and then to `DCM_READY`) via the gRPC interface asynchronously, handling provisioning failures gracefully. Injects prompt startup commands into `--prompt-interactive agy` session or `pi --prompt` session if supplied in `UpRequest` or defaults to issue/repo startup commands. Adjusts issue labels to `container-creating`, `container-ready`, or `container-failed` as appropriate for issue-linked manual containers. Sanitizes container IDs to conform to Devpod's workspace naming conventions (lowercase letters, numbers, and dashes), extracts valid repository clone URLs from issue links, and files detailed startup failure issues automatically on failure.
*   **Startup Failure Deduplication:** Avoids filing duplicate GitHub issues for container startup failures using a helper function that checks for pre-existing open issues with the title `Issue Container Startup Failed`. If writing to the fallback repository (`devcontainer-manager`), it checks for the specific target repository reference in the issue body. Enforces a 65,000 character limit on the log content, truncating and prepending a truncation message if exceeded.
*   **DevPod CLI Serializing Mutex:** Serializes all `devpod` CLI command invocations (`up`, `list`, `ssh`, `stop`, `delete`) across concurrent goroutines using a mutex lock to prevent configuration race conditions on `~/.devpod/config.yaml`.
*   **Pre-Deletion Token Extraction Hook & Closure Reporting:** Prior to container stop/deletion (`devpod stop` / `devpod delete`) during cleanup, automatically extracts token usage inside the running container (`extractTokenUsage`) before stopping it—preventing `devpod ssh` from restarting a just-stopped container while holding `devpodMutex`—with a bounded 30-second timeout context to prevent teardown hangs. Supports zero-token and positive counts from both JSON structures (`total_tokens >= 0`) and plain integer strings (`val >= 0`) as well as comprehensive command diagnostics (including exact executed CLI command, container ID, exit code, and stdout/stderr or explicit no-output indicators) on error, updates in-memory configuration state, and posts a markdown token usage report comment (`### 📊 Devcontainer Closure Token Usage Report`) to associated GitHub issues with non-blocking error handling.
*   **Docker Container Liveness & Auto-Recovery:** Verifies active container status directly against the Docker daemon (`docker ps --format '{{.Names}}|{{.Labels}}'`) before considering a DevPod workspace as running. If an underlying Docker container stops, crashes, or is removed (leaving DevPod reporting `NotFound`), DCM treats it as not running and automatically triggers re-provisioning/recreation.
*   **Periodic Disk Cleanup & High Disk Usage Alerting:** Automatically runs targeted Docker prune routines (container, image, and builder prune) and checks host disk usage via `df -h /` on a 1-hour periodic schedule. Automatically files a GitHub issue on `brotherlogic/devcontainer-manager` if host disk usage strictly exceeds 85% capacity.
*   **Peer Container Closure Notification:** When an issue devcontainer is cleaned up (due to issue closure or removal of seraphine labels), automatically discovers peer issue containers for the same repository and asynchronously injects an `"Issue #<number> has been updated, please refresh"` notification into active/running peer containers' tmux sessions (retrying transient `devpod ssh` / tmux errors with exponential backoff), as well as waking up (`devpod up <peerID> --ide none`), injecting the prompt with backoff retries, and immediately re-hibernating asleep (`container-asleep`) containers while preserving their state labels.
*   **Standalone Daemon & Local Workspace Preservation:** Preserves standalone daemon workspaces (IDs ending with `-daemon`, such as `hometheatre-daemon`) and workspaces provisioned from a local folder (`source.localFolder != ""`) during the extra cleanup pass so host service daemons and local workspaces are not torn down.
*   **Eurorack Issue Devcontainers (`eurorack-` Lifecycle):** Coordinates physical Eurorack power and hardware access for open, assigned issues carrying any `eurorack-` prefixed label (standalone or combined with `seraphine` labels, with `eurorack-` taking precedence):
    *   **Single-Container Exclusivity:** Allows at most one active `eurorack-` container across all managed repositories. Additional eligible `eurorack-` issues wait untouched until the active container is torn down, and issues already labeled `container-failed` are skipped to prevent retry and power-cycling loops.
    *   **Home Assistant Power-On & USB MIDI Readiness Gate:** Before starting the container, calls Home Assistant `switch/turn_on` for the configured entity and polls host ALSA state (`/dev/snd/midiC*D*` and `/proc/asound`) up to `-eurorack_midi_timeout` (default `60s`) until a USB MIDI output port is active.
    *   **Audio Capture Verification & `/dev/snd` Passthrough:** Verifies host ALSA audio capture availability (`/dev/snd/pcmC*D*c`, with optional substring filtering) and wraps `devpod up` with a scoped `docker` shim injecting `-v /dev/snd:/dev/snd`, `--device-cgroup-rule=c 116:* rmw`, and `--group-add <host-audio-gid>`.
    *   **Workflow Prompting:** Injects a startup prompt directing the agent to follow matching workflows in `brotherlogic/eurorack`'s `.agent/workflows` list.
    *   **Hibernation Exemption:** Unconditionally exempts active `eurorack-` containers from hibernation (`container-asleep`), even when standard issue containers reach `-max_issue_containers`.
    *   **Healthy-Teardown Power-Off:** Calls Home Assistant `switch/turn_off` only when tearing down a healthy `eurorack-` container (triggered by issue closure or removal of the `eurorack-` label). Non-Home Assistant startup failures leave the Home Assistant switch state untouched.
    *   **Failure Reporting:** Reports deduplicated, unassigned-safe `Eurorack Power-On Failed` and `Eurorack Power-Off Failed` issues to `brotherlogic/eurorack` (falling back to `brotherlogic/devcontainer-manager` on HTTP 403/404). If power-off fails during healthy teardown, the alert warns that the rack may still be powered on and container teardown still proceeds.
---

## 🛠️ Architecture & Workflow

```mermaid
graph TD
    A[Remote Repository] -->|1. Poll Config Changes| B(Devcontainer Manager)
    B -->|2. Check Template & Shas| C{Rebuild Needed?}
    C -->|Yes| D[Recreate DevPod Container]
    C -->|No| E[Maintain State]
    B -->|3. Read Open GitHub Issues| F{Has Seraphine Label?}
    F -->|Yes| G[Provision Branch Devcontainer]
    F -->|No| H[Ignore]
    D -->|4. Map Ports & Advertise| I[mappings.json]
    G -->|5. Inject startup_command| J[Active tmux Session]
```

---

## 📋 Prerequisites

Before running the Devcontainer Manager, ensure that the following dependencies are installed and available in the daemon host's environment:

*   **Go** (v1.20+)
*   **Docker** / **Podman** (underlying container provider)
*   **DevPod CLI** (`devpod` or `devpod-cli` installed in your path)
*   **GitHub CLI** (`gh`, authenticated to list issues, write pull requests, and manage issue labels)
*   **tmux** (installed inside target devcontainers to support startup command injections)

---

## ⚙️ Installation & Setup

### 1. Automatic systemd User Service Setup (Recommended)
Use the included automated install script to build, configure, and register the manager as a persistent systemd user service.

```bash
./install.sh
```

> [!NOTE]
> The `install.sh` script does not require root privileges for standard setups. Running it executes the following steps:
> 1. Compiles the binary using the local Go environment.
> 2. Places the compiled binary under `~/.local/bin/devcontainer-manager`.
> 3. Creates a systemd unit file at `~/.config/systemd/user/devcontainer-manager.service`.
> 4. Configures lingering (`loginctl enable-linger`) so that the daemon runs in the background even when you are not logged in.
> 5. Reloads systemd and enables the service to start automatically on system boot.

To verify that the service is running successfully:
```bash
systemctl --user status devcontainer-manager
```

To configure optional Home Assistant credentials and Eurorack device filters without hardcoding secrets in the systemd unit file, create `~/.config/devcontainer-manager/env` (loaded via `EnvironmentFile=-%h/.config/devcontainer-manager/env`, where the leading `-` allows the service to start even if the file is absent):

```bash
HASS_URL=http://homeassistant.local:8123
HASS_TOKEN=your-long-lived-access-token
EURORACK_SWITCH_ENTITY=switch.eurorack_power
# Optional substring filters:
# EURORACK_MIDI_DEVICE=MIDI Thing
# EURORACK_AUDIO_DEVICE=USB Audio
```

### 2. Manual Startup
For manual runs or local debugging, you can build and run the binary directly:

```bash
go build -o devcontainer-manager main.go
./devcontainer-manager -container_list container.list.template
```

---

If no custom startup command is supplied via the flag, issue-specific containers will default to injecting a prompt that dynamically references the GitHub issue/bug number they were created for.

## ⌨️ Command-Line Interface (CLI)

The manager supports configuration via the following command-line flags:

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `-once` | `bool` | `false` | Runs the synchronization check once and exits immediately instead of polling in a loop. |
| `-container_list` | `string` | `container.list.template` | The template file specifying the target Git repositories to track and manage. |
| `-max_issue_containers`| `int` | `5` | The maximum number of concurrent issue-based devcontainers allowed to run simultaneously. |
| `-startup_command` | `string` | `""` | A shell command to inject dynamically into the container's primary tmux session once it is active. |
| `-max-concurrency` | `int` | `10` | The maximum number of concurrent repository processing threads/goroutines. |
| `-port` | `int` | `50051` | The port to run the gRPC dashboard service on. |
| `-hass_url` | `string` | `""` (`HASS_URL`) | Home Assistant base URL (falls back to `HASS_URL`). |
| `-hass_token` | `string` | `""` (`HASS_TOKEN`) | Home Assistant long-lived access token (falls back to `HASS_TOKEN`). |
| `-eurorack_switch_entity` | `string` | `""` (`EURORACK_SWITCH_ENTITY`) | Home Assistant switch entity ID for Eurorack power (falls back to `EURORACK_SWITCH_ENTITY`). |
| `-eurorack_midi_device` | `string` | `""` (`EURORACK_MIDI_DEVICE`) | Optional substring filter for matching the host ALSA USB MIDI output device (falls back to `EURORACK_MIDI_DEVICE`). |
| `-eurorack_audio_device` | `string` | `""` (`EURORACK_AUDIO_DEVICE`) | Optional substring filter for matching the host ALSA audio capture device (falls back to `EURORACK_AUDIO_DEVICE`). |
| `-eurorack_midi_timeout` | `duration` | `60s` | Timeout waiting for the Eurorack USB MIDI output device to enumerate after power-on. |

---

## 💾 Caching & State Persistence

DCM keeps track of the active configurations it processes to prevent redundant rebuilds:
*   **Location:** Caches are persisted at `~/.config/devcontainer-manager/tracked_shas.json`.
*   **Behavior:** Stores deterministic composite hashes of tracking files (`devcontainer.json`, `postCreateCommand`, etc.).
*   **Manual Override:** If you need to force a complete rebuild of all managed containers, delete the state file:
    ```bash
    rm ~/.config/devcontainer-manager/tracked_shas.json
    ```

DCM also persists active `eurorack-` container state:
*   **Location:** `~/.config/devcontainer-manager/eurorack_state.json`.
*   **Behavior:** Atomically records the active `eurorack-` container ID, repository, issue number, health status, and start time so daemon restarts reconcile running workspaces, preserve single-container exclusivity, and avoid premature power-off before healthy teardown.

## 🧹 Disk Monitoring & High Disk Usage Alerting

DCM includes disk usage parsing and alerting routines to prevent host disk exhaustion:
* **Disk Usage Threshold Check:** Parses host root filesystem usage (`df -h /`) and checks if usage exceeds the 85% safety threshold.
* **Automated Alerting:** Automatically creates a GitHub issue on `brotherlogic/devcontainer-manager` containing formatted disk status details when disk usage strictly exceeds 85%.
* **Duplicate Alert Prevention:** Checks for existing open high disk usage issues on GitHub before creating a new one, preventing spam when disk usage remains high across periodic checks.

## 📊 gRPC Manager Service (Previously Dashboard)

DCM hosts a gRPC service implementing `ManagerService` defined in `proto/manager.proto` (which replaces and deprecates `dashboard.proto`). This service provides:
*   **Up RPC:** Programmatically trigger the creation of a devcontainer for a specific repository, branch, or issue (with explicit harness selection via `Harness` enum: `HARNESS_UNSPECIFIED`, `HARNESS_ANTIGRAVITY`, `HARNESS_PI`). Automatically checks if the specified branch exists on the target repository and creates it off `main` (or default branch) if missing.
*   **Down RPC:** Terminates and cleans up an existing devcontainer instance/config from the cache by ID.
*   **List RPC:** Retrieves a list of active devcontainers with their metadata, including ID, Request details, current State (`DCM_RECEIVED`, `DCM_READY`, `DCM_FAILED`, etc.), and retry status.
*   **PushPrompt RPC:** Dispatches prompt payloads to target containers in the in-memory cache. Validates container existence (`NotFound` error if missing) and verifies container state is `DCM_READY` (`FailedPrecondition` error if not). Verifies that the tmux session is active (with fallback to the base ID if the session was created without the issue number suffix), and uses `devpod ssh` with `tmux send-keys` to inject the prompt. Retains containers in `DCM_READY` state after prompt execution to allow subsequent prompt calls.
*   **Internal Cache:** The internal server cache now maps containers directly to `DevcontainerConfig`, completely deprecating the old `Container` type and `ListContainers` RPC.
*   **Thread-Safe State persistence:** The state is updated in real-time as devcontainers transition through different lifecycle stages, and integrates with persistent storage (`pstore`).
*   **Identifier Tracking:** Devcontainers associated with specific issues correctly populate their `Identifier` context in the cache, and existing test suites enforce correct schema implementations via the gRPC client layer.

---

## 🔎 Integration Prober CLI

DCM includes a standalone integration prober tool under `cmd/prober/main.go` that validates the end-to-end lifecycle of devcontainer workspaces managed by `devcontainer-manager`.

### Capabilities:
* **GitHub Issue Lifecycle:** Creates a temporary test issue (`[test] <uuid>`) in the target repository.
* **Provisioning Validation:** Submits an `Up` RPC request to the manager using the issue URL.
* **Prompt Loop Verification:** Polls the issue comments until the container posts the first prompt response (`hello`), then calls `PushPrompt` with the second prompt (`goodbye`) and verifies its response.
* **Destruction & Cleanup:** Calls the `Down` RPC, verifies the container is deleted from the `List` RPC, closes the test GitHub issue, and cleans up resources even in case of timeouts or failure.
* **Harness Selection:** Supports `--harness` flag (`antigravity` or `pi`, defaulting to `antigravity`) to specify the execution harness passed in `UpRequest`.
* **Failure Diagnostics:** Outputs all currently running devcontainers if the comment polling times out or fails, enabling easier debugging of provisioning issues.

### Running the Prober:
```bash
go run cmd/prober/main.go --server localhost:50051 --repo brotherlogic/devcontainer-manager --harness antigravity --prompt-1 hello --prompt-2 goodbye --timeout 5m
```

---

## 🤖 Automated GitHub Workflows

The repository includes pre-configured automation workflows under `.github/workflows/`:
*   **Issue Closer Workflow (`issue-closer.yml`):** Runs every 5 minutes to automatically query GitHub's Sub-issues API, closing parent issues once all related child sub-issues are marked closed.
*   **Assign Reviewer Workflow (`assign-reviewer.yml`):** Automatically assigns the repository owner (`brotherlogic`) as a reviewer on new pull requests once validation checks pass.

---

## 🔗 Project Workflows & Contributions
For details on the issue lifecycle, label transitions, and the AI-driven development workflows utilized in this project, refer to the [Issues Workflow Guide (issues.md)](file:///workspaces/devcontainer-manager/issues.md).

## 🧪 Testing
Run the unit test suite using the standard Go test command:
```bash
go test -v ./...
```
The test suite includes extensive mocking of GitHub API responses to verify:
* Successful issue creation on target repositories.
* Fallback write paths when lacking write permissions on target repositories.
* Deduplication of startup failure issues.
* Text truncation for log files exceeding GitHub's body length limits.

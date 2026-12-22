package eurorack

import (
	"bufio"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

const (
	audioGroupName = "audio"
	etcGroupPath   = "/etc/group"
)

// ResolveAudioGID returns the host's numeric GID for the "audio" group using
// user.LookupGroup with a fallback scan of /etc/group.
func ResolveAudioGID() (string, error) {
	return resolveAudioGID(user.LookupGroup, etcGroupPath)
}

func resolveAudioGID(lookup func(string) (*user.Group, error), groupFilePath string) (string, error) {
	var lookupErr error
	if lookup != nil {
		grp, err := lookup(audioGroupName)
		if err == nil && grp != nil {
			gid := strings.TrimSpace(grp.Gid)
			if isNumericGID(gid) {
				return gid, nil
			}
			lookupErr = fmt.Errorf("group %q lookup returned non-numeric GID %q", audioGroupName, grp.Gid)
		} else {
			lookupErr = err
		}
	}

	gid, fileErr := lookupGroupGIDInFile(groupFilePath, audioGroupName)
	if fileErr == nil {
		return gid, nil
	}
	if lookupErr != nil {
		return "", fmt.Errorf("resolve %q GID: lookup failed (%w); fallback failed (%v)", audioGroupName, lookupErr, fileErr)
	}
	return "", fmt.Errorf("resolve %q GID: %w", audioGroupName, fileErr)
}

func lookupGroupGIDInFile(path, groupName string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 3 || parts[0] != groupName {
			continue
		}
		gid := strings.TrimSpace(parts[2])
		if !isNumericGID(gid) {
			return "", fmt.Errorf("non-numeric GID %q for group %q in %s", parts[2], groupName, path)
		}
		return gid, nil
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("group %q not found in %s", groupName, path)
}

func isNumericGID(gid string) bool {
	if gid == "" {
		return false
	}
	for i := 0; i < len(gid); i++ {
		if gid[i] < '0' || gid[i] > '9' {
			return false
		}
	}
	return true
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// PrepareDockerWrapper creates a temporary directory containing an executable
// docker shim script that injects ALSA device, cgroup, and audio group flags
// into "docker run" and "docker create" invocations (without duplicating flags
// that are already present) and passes all other subcommands through unchanged.
func PrepareDockerWrapper(realDockerPath, audioGID string) (wrapperDir string, cleanup func(), err error) {
	if realDockerPath == "" {
		return "", nil, fmt.Errorf("realDockerPath must not be empty")
	}
	if strings.ContainsRune(realDockerPath, 0) {
		return "", nil, fmt.Errorf("realDockerPath must not contain NUL bytes")
	}
	if !isNumericGID(audioGID) {
		return "", nil, fmt.Errorf("audioGID must be numeric, got %q", audioGID)
	}

	wrapperDir, err = os.MkdirTemp("", "dcm-eurorack-docker-*")
	if err != nil {
		return "", nil, fmt.Errorf("create docker wrapper dir: %w", err)
	}

	script := fmt.Sprintf(`#!/bin/bash
set -euo pipefail

REAL_DOCKER=%s
AUDIO_GID=%s

args=("$@")
num_args=${#args[@]}
subcmd_idx=-1
i=0

while (( i < num_args )); do
  arg="${args[$i]}"
  case "$arg" in
    --config|-c|--context|-H|--host|-l|--log-level|--tlscacert|--tlscert|--tlskey)
      i=$((i + 2))
      ;;
    --)
      break
      ;;
    -*)
      i=$((i + 1))
      ;;
    *)
      subcmd_idx=$i
      break
      ;;
  esac
done

if (( subcmd_idx < 0 )); then
  exec "$REAL_DOCKER" "$@"
fi

subcmd="${args[$subcmd_idx]}"
if [[ "$subcmd" != "run" && "$subcmd" != "create" ]]; then
  exec "$REAL_DOCKER" "$@"
fi

has_snd_vol=0
has_cgroup_rule=0
has_group_add=0
j=$((subcmd_idx + 1))

while (( j < num_args )); do
  arg="${args[$j]}"
  case "$arg" in
    --)
      break
      ;;
    -v|--volume)
      if (( j + 1 < num_args )); then
        next_arg="${args[$((j + 1))]}"
        case "$next_arg" in
          /dev/snd:/dev/snd|/dev/snd:/dev/snd:*)
            has_snd_vol=1
            ;;
        esac
        j=$((j + 2))
        continue
      fi
      ;;
    -v=/dev/snd:/dev/snd|-v=/dev/snd:/dev/snd:*|--volume=/dev/snd:/dev/snd|--volume=/dev/snd:/dev/snd:*|-v/dev/snd:/dev/snd|-v/dev/snd:/dev/snd:*)
      has_snd_vol=1
      ;;
    --device-cgroup-rule|--device-cgroup-rule=*)
      has_cgroup_rule=1
      ;;
    --group-add|--group-add=*)
      has_group_add=1
      ;;
  esac
  j=$((j + 1))
done

new_args=("${args[@]:0:$((subcmd_idx + 1))}")
if (( has_snd_vol == 0 )); then
  new_args+=("-v" "/dev/snd:/dev/snd")
fi
if (( has_cgroup_rule == 0 )); then
  new_args+=("--device-cgroup-rule=c 116:* rmw")
fi
if (( has_group_add == 0 )); then
  new_args+=("--group-add" "$AUDIO_GID")
fi
if (( subcmd_idx + 1 < num_args )); then
  new_args+=("${args[@]:$((subcmd_idx + 1))}")
fi

exec "$REAL_DOCKER" "${new_args[@]}"
`, shellQuote(realDockerPath), shellQuote(audioGID))

	wrapperPath := filepath.Join(wrapperDir, "docker")
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		_ = os.RemoveAll(wrapperDir)
		return "", nil, fmt.Errorf("write docker wrapper script: %w", err)
	}
	if err := os.Chmod(wrapperPath, 0o755); err != nil {
		_ = os.RemoveAll(wrapperDir)
		return "", nil, fmt.Errorf("chmod docker wrapper script: %w", err)
	}

	cleanup = func() {
		_ = os.RemoveAll(wrapperDir)
	}
	return wrapperDir, cleanup, nil
}

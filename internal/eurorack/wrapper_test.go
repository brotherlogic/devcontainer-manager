package eurorack

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

func createFakeDocker(t *testing.T, dir string) (dockerPath, argsFile string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	argsFile = filepath.Join(t.TempDir(), "args.bin")
	dockerPath = filepath.Join(dir, "docker")
	script := `#!/bin/bash
set -euo pipefail
if (( $# == 0 )); then
  : > "$FAKE_DOCKER_ARGS_FILE"
else
  printf '%s\0' "$@" > "$FAKE_DOCKER_ARGS_FILE"
fi
`
	if err := os.WriteFile(dockerPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	if err := os.Chmod(dockerPath, 0o755); err != nil {
		t.Fatalf("chmod fake docker: %v", err)
	}
	return dockerPath, argsFile
}

func runWrapper(t *testing.T, wrapperDir, argsFile string, args ...string) []string {
	t.Helper()
	_ = os.Remove(argsFile)
	wrapperPath := filepath.Join(wrapperDir, "docker")
	cmd := exec.Command(wrapperPath, args...)
	cmd.Env = append(os.Environ(), "FAKE_DOCKER_ARGS_FILE="+argsFile)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wrapper %v failed: %v\noutput: %s", args, err, string(out))
	}
	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args file: %v", err)
	}
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	got := make([]string, len(parts))
	for i, p := range parts {
		got[i] = string(p)
	}
	return got
}

func TestResolveAudioGID(t *testing.T) {
	gid, err := ResolveAudioGID()
	if err != nil {
		t.Fatalf("ResolveAudioGID() error = %v", err)
	}
	if gid == "" {
		t.Fatalf("ResolveAudioGID() returned empty GID")
	}
	if _, err := strconv.Atoi(gid); err != nil {
		t.Fatalf("ResolveAudioGID() returned non-numeric GID %q: %v", gid, err)
	}
}

func TestResolveAudioGID_FallbackAndErrors(t *testing.T) {
	t.Run("lookup succeeds without reading file", func(t *testing.T) {
		gid, err := resolveAudioGID(func(name string) (*user.Group, error) {
			if name != "audio" {
				t.Fatalf("unexpected group lookup name %q", name)
			}
			return &user.Group{Name: "audio", Gid: "29"}, nil
		}, filepath.Join(t.TempDir(), "does-not-exist"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gid != "29" {
			t.Fatalf("got gid %q, want %q", gid, "29")
		}
	})

	t.Run("lookup fails falls back to group file", func(t *testing.T) {
		groupFile := filepath.Join(t.TempDir(), "group")
		content := "# comment line\n\nroot:x:0:\naudiox:x:99:\naudio:x:42:vscode\nvideo:x:44:\n"
		if err := os.WriteFile(groupFile, []byte(content), 0o644); err != nil {
			t.Fatalf("write group file: %v", err)
		}
		gid, err := resolveAudioGID(func(string) (*user.Group, error) {
			return nil, errors.New("lookup unavailable")
		}, groupFile)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gid != "42" {
			t.Fatalf("got gid %q, want %q", gid, "42")
		}
	})

	t.Run("missing audio entry returns error", func(t *testing.T) {
		groupFile := filepath.Join(t.TempDir(), "group")
		content := "root:x:0:\nvideo:x:44:\n"
		if err := os.WriteFile(groupFile, []byte(content), 0o644); err != nil {
			t.Fatalf("write group file: %v", err)
		}
		if _, err := resolveAudioGID(func(string) (*user.Group, error) {
			return nil, errors.New("lookup unavailable")
		}, groupFile); err == nil {
			t.Fatal("expected error when audio group missing, got nil")
		}
	})

	t.Run("non-numeric gid in group file returns error", func(t *testing.T) {
		groupFile := filepath.Join(t.TempDir(), "group")
		content := "audio:x:notanumber:\n"
		if err := os.WriteFile(groupFile, []byte(content), 0o644); err != nil {
			t.Fatalf("write group file: %v", err)
		}
		if _, err := resolveAudioGID(func(string) (*user.Group, error) {
			return nil, errors.New("lookup unavailable")
		}, groupFile); err == nil {
			t.Fatal("expected error for non-numeric gid, got nil")
		}
	})
}

func TestPrepareDockerWrapper_RunAndCreateInjection(t *testing.T) {
	dockerPath, argsFile := createFakeDocker(t, t.TempDir())
	wrapperDir, cleanup, err := PrepareDockerWrapper(dockerPath, "29")
	if err != nil {
		t.Fatalf("PrepareDockerWrapper error = %v", err)
	}
	defer cleanup()

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "run with spaces and glob char",
			args: []string{"run", "--rm", "-e", "FOO=bar baz", "alpine", "echo", "hello * world"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"--rm", "-e", "FOO=bar baz", "alpine", "echo", "hello * world",
			},
		},
		{
			name: "create with name",
			args: []string{"create", "--name", "dev1", "ubuntu"},
			want: []string{
				"create",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"--name", "dev1", "ubuntu",
			},
		},
		{
			name: "run with no trailing args",
			args: []string{"run"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runWrapper(t, wrapperDir, argsFile, tc.args...)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got argv %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestPrepareDockerWrapper_GlobalFlagsBeforeSubcommand(t *testing.T) {
	dockerPath, argsFile := createFakeDocker(t, t.TempDir())
	wrapperDir, cleanup, err := PrepareDockerWrapper(dockerPath, "29")
	if err != nil {
		t.Fatalf("PrepareDockerWrapper error = %v", err)
	}
	defer cleanup()

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "host and debug before run",
			args: []string{"-H", "unix:///var/run/docker.sock", "--debug", "run", "--rm", "alpine"},
			want: []string{
				"-H", "unix:///var/run/docker.sock", "--debug", "run",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"--rm", "alpine",
			},
		},
		{
			name: "multiple global flags before create",
			args: []string{
				"--context", "myctx",
				"--config", "/tmp/docker-cfg",
				"-l", "debug",
				"--tlsverify",
				"--host=tcp://127.0.0.1:2375",
				"create", "ubuntu",
			},
			want: []string{
				"--context", "myctx",
				"--config", "/tmp/docker-cfg",
				"-l", "debug",
				"--tlsverify",
				"--host=tcp://127.0.0.1:2375",
				"create",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"ubuntu",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runWrapper(t, wrapperDir, argsFile, tc.args...)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got argv %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestPrepareDockerWrapper_NoDuplicateFlags(t *testing.T) {
	dockerPath, argsFile := createFakeDocker(t, t.TempDir())
	wrapperDir, cleanup, err := PrepareDockerWrapper(dockerPath, "29")
	if err != nil {
		t.Fatalf("PrepareDockerWrapper error = %v", err)
	}
	defer cleanup()

	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "existing -v /dev/snd:/dev/snd skipped",
			args: []string{"run", "-v", "/dev/snd:/dev/snd", "alpine"},
			want: []string{
				"run",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"-v", "/dev/snd:/dev/snd", "alpine",
			},
		},
		{
			name: "existing --volume=/dev/snd:/dev/snd:rw skipped",
			args: []string{"run", "--volume=/dev/snd:/dev/snd:rw", "alpine"},
			want: []string{
				"run",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"--volume=/dev/snd:/dev/snd:rw", "alpine",
			},
		},
		{
			name: "unrelated -v /tmp:/tmp does not skip /dev/snd",
			args: []string{"run", "-v", "/tmp:/tmp", "alpine"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29",
				"-v", "/tmp:/tmp", "alpine",
			},
		},
		{
			name: "existing --device-cgroup-rule= skipped",
			args: []string{"run", "--device-cgroup-rule=c 116:* rmw", "alpine"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--group-add", "29",
				"--device-cgroup-rule=c 116:* rmw", "alpine",
			},
		},
		{
			name: "existing --device-cgroup-rule two tokens skipped",
			args: []string{"run", "--device-cgroup-rule", "c 116:* rmw", "alpine"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--group-add", "29",
				"--device-cgroup-rule", "c 116:* rmw", "alpine",
			},
		},
		{
			name: "existing --group-add two tokens skipped",
			args: []string{"run", "--group-add", "29", "alpine"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add", "29", "alpine",
			},
		},
		{
			name: "existing --group-add= skipped",
			args: []string{"run", "--group-add=29", "alpine"},
			want: []string{
				"run",
				"-v", "/dev/snd:/dev/snd",
				"--device-cgroup-rule=c 116:* rmw",
				"--group-add=29", "alpine",
			},
		},
		{
			name: "all three flags already present",
			args: []string{"run", "-v", "/dev/snd:/dev/snd", "--device-cgroup-rule=c 116:* rmw", "--group-add", "29", "alpine"},
			want: []string{"run", "-v", "/dev/snd:/dev/snd", "--device-cgroup-rule=c 116:* rmw", "--group-add", "29", "alpine"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runWrapper(t, wrapperDir, argsFile, tc.args...)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got argv %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestPrepareDockerWrapper_PassthroughSubcommands(t *testing.T) {
	dockerPath, argsFile := createFakeDocker(t, t.TempDir())
	wrapperDir, cleanup, err := PrepareDockerWrapper(dockerPath, "29")
	if err != nil {
		t.Fatalf("PrepareDockerWrapper error = %v", err)
	}
	defer cleanup()

	tests := []struct {
		name string
		args []string
	}{
		{name: "ps", args: []string{"ps", "-a"}},
		{name: "exec", args: []string{"exec", "-it", "c1", "bash"}},
		{name: "inspect", args: []string{"inspect", "--format", "{{.State.Running}}", "c1"}},
		{name: "build", args: []string{"build", "-t", "test:latest", "."}},
		{name: "global flag with ps", args: []string{"-H", "unix:///var/run/docker.sock", "ps"}},
		{name: "version flag", args: []string{"--version"}},
		{name: "no args", args: nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := runWrapper(t, wrapperDir, argsFile, tc.args...)
			if !reflect.DeepEqual(got, tc.args) {
				t.Fatalf("got argv %#v, want %#v", got, tc.args)
			}
		})
	}
}

func TestPrepareDockerWrapper_Cleanup(t *testing.T) {
	dockerPath, _ := createFakeDocker(t, t.TempDir())
	wrapperDir, cleanup, err := PrepareDockerWrapper(dockerPath, "29")
	if err != nil {
		t.Fatalf("PrepareDockerWrapper error = %v", err)
	}

	wrapperPath := filepath.Join(wrapperDir, "docker")
	info, err := os.Stat(wrapperPath)
	if err != nil {
		t.Fatalf("stat wrapper before cleanup: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o755 {
		t.Fatalf("wrapper perm = %o, want 755", perm)
	}

	cleanup()
	if _, err := os.Stat(wrapperDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected wrapperDir removed after cleanup, stat err = %v", err)
	}
	// Calling cleanup twice should be safe.
	cleanup()
}

func TestPrepareDockerWrapper_ValidationAndQuotedPath(t *testing.T) {
	validDocker, _ := createFakeDocker(t, t.TempDir())

	t.Run("invalid arguments", func(t *testing.T) {
		if _, _, err := PrepareDockerWrapper("", "29"); err == nil {
			t.Fatal("expected error for empty realDockerPath")
		}
		if _, _, err := PrepareDockerWrapper(validDocker, ""); err == nil {
			t.Fatal("expected error for empty audioGID")
		}
		if _, _, err := PrepareDockerWrapper(validDocker, "audio"); err == nil {
			t.Fatal("expected error for non-numeric audioGID")
		}
		if _, _, err := PrepareDockerWrapper(validDocker, "29; echo bad"); err == nil {
			t.Fatal("expected error for shell metacharacters in audioGID")
		}
	})

	t.Run("docker path with spaces", func(t *testing.T) {
		spacedDir := filepath.Join(t.TempDir(), "my docker dir")
		spacedDocker, argsFile := createFakeDocker(t, spacedDir)
		wrapperDir, cleanup, err := PrepareDockerWrapper(spacedDocker, "29")
		if err != nil {
			t.Fatalf("PrepareDockerWrapper error = %v", err)
		}
		defer cleanup()

		got := runWrapper(t, wrapperDir, argsFile, "run", "--rm", "alpine")
		want := []string{
			"run",
			"-v", "/dev/snd:/dev/snd",
			"--device-cgroup-rule=c 116:* rmw",
			"--group-add", "29",
			"--rm", "alpine",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got argv %#v, want %#v", got, want)
		}
	})
}

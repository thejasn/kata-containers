// Copyright (c) 2026 Red Hat Inc.
//
// SPDX-License-Identifier: Apache-2.0
//

package resourcecontrol

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/containerd/cgroups/v3"
	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
)

// TestSandboxScopeStopKillsScopeMember reproduces the trigger of the
// /run/vc/sbs leak (KATA-6656, upstream kata-containers#13982).
//
// With sandbox_cgroup_only=true and systemd cgroups,
// NewSandboxResourceController() registers the calling process (the shim)
// inside the sandbox scope:
//
//	createCgroupsSystemd(slice, unit, os.Getpid())
//
// During sandbox teardown the shim then calls LinuxCgroup.Delete() ->
// DeleteSystemd() -> StopUnit on that very scope while it is still a member.
// systemd signals every process in the scope, so the shim is killed
// mid-Delete(), before Sandbox.Delete() reaches store.Destroy() and the
// sandbox persist directory (/run/vc/sbs/<id>) is left behind.
//
// A child process plays the shim: it creates the sandbox resource controller
// (landing inside the scope itself) and then deletes it, exactly as the shim
// does during teardown. On unfixed code the child is killed by the scope's
// stop signal before Delete() returns. A fix (e.g. moving the shim out of
// the scope before stopping the unit, or never putting it there) makes the
// child survive and Delete() return cleanly -- the test's marked assertions
// are what a fix must flip.
const (
	// envScopeSelfKillChild marks the child process of the re-exec.
	envScopeSelfKillChild = "KATA_TEST_SCOPE_SELFKILL_CHILD"

	// exitKilledByScopeStop is the exit code the child uses to report it was
	// killed by the scope's stop signal before Delete() returned.
	exitKilledByScopeStop = 42
)

// scopeSelfKillChild is the child half of the test. It mirrors the shim's
// lifecycle: create the sandbox resource controller while living inside it,
// then delete it as part of teardown.
func scopeSelfKillChild(markerDir, cgroupPath string) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	go func() {
		<-sigCh
		os.WriteFile(filepath.Join(markerDir, "killed-by-scope-stop"), []byte{}, 0o600)
		os.Exit(exitKilledByScopeStop)
	}()

	resources := specs.LinuxResources{}
	controller, err := NewSandboxResourceController(cgroupPath, &resources, true, false)
	if err != nil {
		os.WriteFile(filepath.Join(markerDir, "create-error"), []byte(err.Error()), 0o600)
		os.Exit(3)
	}

	// The scope now exists and this process is inside it, exactly like the
	// shim after sandbox creation with sandbox_cgroup_only=true.
	os.WriteFile(filepath.Join(markerDir, "ready"), []byte{}, 0o600)

	// The shim's teardown: delete the sandbox resource controller while we
	// are still a member of its scope.
	if err := controller.Delete(); err != nil {
		os.WriteFile(filepath.Join(markerDir, "delete-error"), []byte(err.Error()), 0o600)
		os.WriteFile(filepath.Join(markerDir, "survived"), []byte{}, 0o600)
		os.Exit(4)
	}

	// Fixed behaviour: Delete() returns without the scope stop killing us.
	os.WriteFile(filepath.Join(markerDir, "survived"), []byte{}, 0o600)
	os.Exit(0)
}

func TestSandboxScopeStopKillsScopeMember(t *testing.T) {
	assert := assert.New(t)

	if os.Getenv(envScopeSelfKillChild) != "" {
		scopeSelfKillChild(os.Getenv(envScopeSelfKillChild), os.Getenv("KATA_TEST_SCOPE_SELFKILL_PATH"))
		return
	}

	if os.Geteuid() != 0 {
		t.Skip("test requires root: needs to create a transient systemd scope")
	}
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("test requires a running systemd as init system")
	}
	if cgroups.Mode() != cgroups.Unified {
		t.Skip("test requires cgroup v2 (unified mode)")
	}

	markerDir := t.TempDir()
	cgroupPath := fmt.Sprintf("system.slice:kata-selfkill:%d", os.Getpid())

	cmd := exec.Command(os.Args[0], "-test.run", "TestSandboxScopeStopKillsScopeMember", "-test.timeout=60s")
	cmd.Env = append(os.Environ(),
		envScopeSelfKillChild+"="+markerDir,
		"KATA_TEST_SCOPE_SELFKILL_PATH="+cgroupPath,
	)

	runErr := cmd.Run()
	exitCode := 0
	if ee, ok := runErr.(*exec.ExitError); ok {
		exitCode = ee.ExitCode()
	}

	markerExists := func(name string) bool {
		_, err := os.Stat(filepath.Join(markerDir, name))
		return err == nil
	}

	// Give a clear failure if the child never got as far as creating the
	// scope: that is an infrastructure problem, not the behaviour under
	// test.
	if !markerExists("ready") {
		if markerExists("create-error") {
			data, _ := os.ReadFile(filepath.Join(markerDir, "create-error"))
			t.Fatalf("child failed to create the sandbox resource controller: %s", string(data))
		}
		t.Fatalf("child never reported readiness (exit code %d, run error %v)", exitCode, runErr)
	}

	// CURRENT behaviour (the bug): the child is killed by the scope's stop
	// signal while blocked inside Delete(), i.e. exactly the way the shim
	// dies mid-teardown with sandbox_cgroup_only=true.
	assert.Equal(exitKilledByScopeStop, exitCode,
		"BUG REPRODUCED (KATA-6656 / kata-containers#13982): the process that "+
			"creates the sandbox scope is killed by its own scope's stop")
	assert.True(markerExists("killed-by-scope-stop"),
		"the scope stop delivered the termination signal to the scope member")
	assert.False(markerExists("survived"),
		"Delete() must not have returned: on unfixed code the scope stop kills the caller first")

	// A fix must flip the three assertions above: the child should survive
	// Delete() (exit code 0, survived marker present, no kill marker).
}

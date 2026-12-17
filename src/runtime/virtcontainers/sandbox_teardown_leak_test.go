// Copyright (c) 2026 Red Hat Inc.
//
// SPDX-License-Identifier: Apache-2.0
//

package virtcontainers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kata-containers/kata-containers/src/runtime/pkg/device/config"
	"github.com/kata-containers/kata-containers/src/runtime/pkg/device/manager"
	"github.com/kata-containers/kata-containers/src/runtime/virtcontainers/persist/fs"
	"github.com/kata-containers/kata-containers/src/runtime/virtcontainers/types"
	"github.com/stretchr/testify/assert"
)

// TestSandboxDeleteRunningSandboxLeaksStoreDir documents the /run/vc/sbs leak
// (KATA-6656, upstream kata-containers#13982).
//
// Sandbox.Delete() enforces a state guard before it does any cleanup:
//
//	if s.state.State != types.StateReady && ... != types.StateStopped {
//		return fmt.Errorf("Sandbox not ready, paused or stopped, impossible to delete")
//	}
//
// The guard returns BEFORE s.store.Destroy(s.id), which is the only call in
// the whole runtime that removes the sandbox persist directory
// (/run/vc/sbs/<id>, created by persist.ToDisk on every state save).
//
// A sandbox therefore leaks its persist directory whenever Delete() is
// reached while the sandbox is still Running. That happens in the field
// whenever the shim dies during Stop() -- for example when CRI-O's kill
// timeout fires, or (the dominant trigger with sandbox_cgroup_only=true)
// when resourceControllerDelete() -> DeleteSystemd() -> StopUnit stops the
// sandbox scope while the shim itself is still a member of that scope.
// Nothing in the runtime ever retries the delete or sweeps orphaned
// directories, so one interrupted teardown is a permanent orphan until the
// host reboots.
//
// This test asserts the CURRENT (leaking) behaviour so the bug is visible in
// CI. A fix should flip the marked assertions: a sandbox that reaches
// Delete() without having stopped must still have its persist directory
// removed (or the guard must be removed in favour of a forced teardown).
func TestSandboxDeleteRunningSandboxLeaksStoreDir(t *testing.T) {
	ctx := context.Background()

	store, err := fs.MockAutoInit()
	assert.NoError(t, err)
	assert.NotNil(t, store)

	network, err := NewNetwork()
	assert.NoError(t, err)

	sandboxID := "running-sandbox-delete-leak"
	sandbox := &Sandbox{
		ctx:        ctx,
		id:         sandboxID,
		agent:      &kataAgent{},
		hypervisor: &mockHypervisor{},
		devManager: manager.NewDeviceManager(config.VirtioSCSI, false, "", 0, nil),
		store:      store,
		fsShare:    &noOpFilesystemSharer{},
		network:    network,
		config: &SandboxConfig{
			ID: sandboxID,
		},
		// Simulate the on-disk situation of a shim killed during Stop():
		// the sandbox never reached StateStopped.
		state: types.SandboxState{
			State: types.StateRunning,
		},
		containers: make(map[string]*Container),
	}

	// Persist the sandbox: this creates /run/vc/sbs/<id> (in the mock
	// testing root), exactly as the real runtime does on every state save.
	err = sandbox.storeSandbox(ctx)
	assert.NoError(t, err)

	sandboxDir := filepath.Join(store.RunStoragePath(), sandboxID)
	_, err = os.Stat(sandboxDir)
	assert.NoError(t, err, "sandbox persist directory must exist after storeSandbox()")

	err = sandbox.Delete(ctx)

	// CURRENT behaviour: Delete refuses a Running sandbox.
	assert.Error(t, err, "Delete() must refuse a Running sandbox")

	// CURRENT behaviour: THE LEAK. The persist directory survives the
	// failed Delete() and nothing will ever remove it.
	_, statErr := os.Stat(sandboxDir)
	assert.False(t, os.IsNotExist(statErr),
		"LEAK (KATA-6656): sandbox persist directory %s still exists after a failed Delete(); "+
			"no retry or garbage collection exists, so it is a permanent orphan", sandboxDir)
}

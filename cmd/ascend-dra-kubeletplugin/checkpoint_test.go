/*
 * Copyright The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	checkpointapi "github.com/Project-HAMi/dra-lib/api/checkpoint/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

// fixtureCheckpointState is the content of testdata/legacy-checkpoint.json,
// which was written by the kubelet checkpointmanager-based code.
func fixtureCheckpointState() *CheckpointState {
	return &CheckpointState{
		PreparedClaims: PreparedClaims{
			"claim-uid-1": PreparedDevices{
				{
					Device: drapbv1.Device{RequestNames: []string{"npu"}, PoolName: "node-a", DeviceName: "npu-0", CDIDeviceIDs: []string{"ascend.project-hami.io/npu=claim-uid-1-npu-0"}},
					ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{
						Env:         []string{"ASCEND_VISIBLE_DEVICES=0"},
						DeviceNodes: []*cdispec.DeviceNode{{Path: "/dev/davinci0"}},
					}},
				},
				{
					Device: drapbv1.Device{RequestNames: []string{"vnpu"}, PoolName: "node-a", DeviceName: "npu-1-vir02", CDIDeviceIDs: []string{"ascend.project-hami.io/npu=claim-uid-1-npu-1-vir02"}},
				},
			},
			"claim-uid-2": PreparedDevices{
				{Device: drapbv1.Device{PoolName: "node-a", DeviceName: "npu-2"}},
			},
		},
	}
}

func TestCheckpointRoundtrip(t *testing.T) {
	store, err := newCheckpointStore(t.TempDir())
	require.NoError(t, err)
	state := &DeviceState{checkpoints: store}

	got, err := state.getCheckpoint()
	require.NoError(t, err)
	assert.Equal(t, newCheckpointState(), got)

	require.NoError(t, state.putCheckpoint(fixtureCheckpointState()))
	got, err = state.getCheckpoint()
	require.NoError(t, err)
	assert.Equal(t, fixtureCheckpointState(), got)
}

// TestLegacyCheckpointMigrates checks that a checkpoint written by the kubelet
// checkpointmanager-based driver is migrated (deprecated, will be removed in a future version).
func TestLegacyCheckpointMigrates(t *testing.T) {
	legacy, err := os.ReadFile("testdata/legacy-checkpoint.json")
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, DriverPluginCheckpointFile)
	require.NoError(t, os.WriteFile(path, legacy, 0o600))
	store, err := newCheckpointStore(dir)
	require.NoError(t, err)
	state := &DeviceState{checkpoints: store}

	got, err := state.getCheckpoint()
	require.NoError(t, err)
	assert.Equal(t, fixtureCheckpointState(), got)
	migrated, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(migrated), `"apiVersion":"checkpoint.internal.project-hami.io/v1"`)
	assert.Contains(t, string(migrated), `"driverName":"ascend.project-hami.io"`)

	got, err = state.getCheckpoint()
	require.NoError(t, err)
	assert.Equal(t, fixtureCheckpointState(), got)
	again, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, migrated, again)
}

type countingCheckpointStore struct {
	checkpointStore
	writes int
}

func (c *countingCheckpointStore) Write(cp *checkpointapi.Checkpoint) error {
	c.writes++
	return c.checkpointStore.Write(cp)
}

func TestKubeletCallWritesCheckpointOnce(t *testing.T) {
	enableHAMivNPUCore(t)
	driver, _, _ := newMockE2EDriver(t)
	counter := &countingCheckpointStore{checkpointStore: driver.state.checkpoints}
	driver.state.checkpoints = counter
	claims := []*resourceapi.ResourceClaim{
		allocatedClaim("a", "claim-a", "npu-0-0", nil),
		allocatedClaim("b", "claim-b", "npu-0-0", nil),
	}
	var refs []kubeletplugin.NamespacedObject
	for _, claim := range claims {
		claim.Status.Allocation.Devices.Results[0].ConsumedCapacity = libvNPUConsumedCapacity("1Gi", 50)
		refs = append(refs, kubeletplugin.NamespacedObject{
			NamespacedName: types.NamespacedName{Namespace: claim.Namespace, Name: claim.Name}, UID: claim.UID,
		})
	}

	prepared, err := driver.PrepareResourceClaims(context.Background(), claims)
	require.NoError(t, err)
	for _, claim := range claims {
		require.NoError(t, prepared[claim.UID].Err)
		assertPreparedClaimExists(t, driver.state, string(claim.UID))
	}
	assert.Equal(t, 1, counter.writes)

	unprepared, err := driver.UnprepareResourceClaims(context.Background(), refs)
	require.NoError(t, err)
	for _, claim := range claims {
		require.NoError(t, unprepared[claim.UID])
		assertPreparedClaimMissing(t, driver.state, string(claim.UID))
	}
	assert.Equal(t, 2, counter.writes)
}

func TestKubeletCallCheckpointFailureRollsBackAllClaims(t *testing.T) {
	enableHAMivNPUCore(t)
	driver, _, cdiRoot := newMockE2EDriver(t)
	driver.state.checkpoints = failingCheckpointStore{driver.state.checkpoints}
	claims := []*resourceapi.ResourceClaim{
		allocatedClaim("a", "claim-a", "npu-0-0", nil),
		allocatedClaim("b", "claim-b", "npu-0-0", nil),
	}
	for _, claim := range claims {
		claim.Status.Allocation.Devices.Results[0].ConsumedCapacity = libvNPUConsumedCapacity("1Gi", 50)
	}

	prepared, err := driver.PrepareResourceClaims(context.Background(), claims)
	require.NoError(t, err)
	for _, claim := range claims {
		require.ErrorContains(t, prepared[claim.UID].Err, "injected checkpoint failure")
		assert.False(t, claimSpecContains(t, cdiRoot, string(claim.UID)))
		assert.NoDirExists(t, filepath.Join(driver.state.libvNPUHostPath, "containers", string(claim.UID)))
	}
}

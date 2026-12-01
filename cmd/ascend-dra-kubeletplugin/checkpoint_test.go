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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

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
	"maps"
	"path/filepath"
	"slices"

	checkpointapi "github.com/Project-HAMi/dra-lib/api/checkpoint/v1"
	"github.com/Project-HAMi/dra-lib/checkpoint"
	"k8s.io/apimachinery/pkg/types"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	"github.com/Project-HAMi/hami-dra-driver/pkg/consts"
)

// checkpointGroup is the API group of the checkpoint shared by the HAMi DRA drivers.
const checkpointGroup = "checkpoint.internal.project-hami.io"

type checkpointStore interface {
	Read() (*checkpointapi.Checkpoint, error)
	Write(*checkpointapi.Checkpoint) error
}

// newCheckpointStore opens the driver checkpoint in dir. A legacy kubelet
// checkpointmanager file is migrated on first read; that is deprecated and will be removed in a future version.
func newCheckpointStore(dir string) (*checkpoint.Store, error) {
	return checkpoint.NewStore(filepath.Join(dir, DriverPluginCheckpointFile),
		checkpoint.Options{Group: checkpointGroup, DriverName: consts.DriverName})
}

func (s *DeviceState) getCheckpoint() (*CheckpointState, error) {
	cp, err := s.checkpoints.Read()
	if err != nil {
		return nil, err
	}
	return checkpointStateFromAPI(cp), nil
}

func (s *DeviceState) putCheckpoint(state *CheckpointState) error {
	return s.checkpoints.Write(checkpointStateToAPI(state))
}

// CheckpointState is the driver state persisted in the checkpoint, in the
// form the driver works with.
type CheckpointState struct {
	PreparedClaims PreparedClaims
	NodeBootID     string
}

func newCheckpointState() *CheckpointState {
	return &CheckpointState{PreparedClaims: make(PreparedClaims)}
}

func checkpointStateToAPI(state *CheckpointState) *checkpointapi.Checkpoint {
	checkpoint := &checkpointapi.Checkpoint{NodeBootID: state.NodeBootID}
	for _, uid := range slices.Sorted(maps.Keys(state.PreparedClaims)) {
		claim := checkpointapi.PreparedClaim{UID: types.UID(uid)}
		for _, pd := range state.PreparedClaims[uid] {
			claim.Devices = append(claim.Devices, preparedDeviceToAPI(pd))
		}
		checkpoint.PreparedClaims = append(checkpoint.PreparedClaims, claim)
	}
	return checkpoint
}

func preparedDeviceToAPI(pd *PreparedDevice) checkpointapi.PreparedDevice {
	device := checkpointapi.PreparedDevice{
		Device: checkpointapi.Device{
			Requests:     pd.RequestNames,
			PoolName:     pd.PoolName,
			DeviceName:   pd.DeviceName,
			CDIDeviceIDs: pd.CDIDeviceIDs,
		},
	}
	if pd.ContainerEdits != nil && pd.ContainerEdits.ContainerEdits != nil {
		device.ContainerEdits = &checkpointapi.ContainerEdits{ContainerEdits: *pd.ContainerEdits.ContainerEdits}
	}
	return device
}

func checkpointStateFromAPI(checkpoint *checkpointapi.Checkpoint) *CheckpointState {
	state := newCheckpointState()
	state.NodeBootID = checkpoint.NodeBootID
	for _, claim := range checkpoint.PreparedClaims {
		devices := make(PreparedDevices, 0, len(claim.Devices))
		for i := range claim.Devices {
			devices = append(devices, preparedDeviceFromAPI(&claim.Devices[i]))
		}
		state.PreparedClaims[string(claim.UID)] = devices
	}
	return state
}

func preparedDeviceFromAPI(device *checkpointapi.PreparedDevice) *PreparedDevice {
	pd := &PreparedDevice{
		Device: drapbv1.Device{
			RequestNames: device.Device.Requests,
			PoolName:     device.Device.PoolName,
			DeviceName:   device.Device.DeviceName,
			CDIDeviceIDs: device.Device.CDIDeviceIDs,
		},
	}
	if device.ContainerEdits != nil {
		pd.ContainerEdits = &cdiapi.ContainerEdits{ContainerEdits: &device.ContainerEdits.ContainerEdits}
	}
	return pd
}

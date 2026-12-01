/*
 * Copyright 2023 The Kubernetes Authors.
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
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/Project-HAMi/hami-dra-driver/internal/monitor"
	"github.com/Project-HAMi/hami-dra-driver/pkg/featuregates"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	coreclientset "k8s.io/client-go/kubernetes"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
)

type driver struct {
	client      coreclientset.Interface
	helper      pluginHelper
	state       *DeviceState
	healthcheck *healthcheck
	metrics     *monitor.Monitor
	cancelCtx   func(error)
	nodeName    string
}

type pluginHelper interface {
	PublishResources(context.Context, resourceslice.DriverResources) error
	Stop()
}

func NewDriver(ctx context.Context, config *Config) (*driver, error) {
	driver := &driver{
		client:    config.coreclient,
		cancelCtx: config.cancelMainCtx,
		nodeName:  config.flags.nodeName,
	}

	state, err := NewDeviceState(config)
	if err != nil {
		return nil, err
	}
	driver.state = state

	helper, err := kubeletplugin.Start(
		ctx,
		driver,
		kubeletplugin.KubeClient(config.coreclient),
		kubeletplugin.NodeName(config.flags.nodeName),
		kubeletplugin.DriverName(DriverDomainName),
		kubeletplugin.RegistrarDirectoryPath(config.flags.kubeletRegistrarDirectoryPath),
		kubeletplugin.PluginDataDirectoryPath(config.DriverPluginPath()),
	)
	if err != nil {
		return nil, err
	}
	driver.helper = helper

	driver.syncAllocatable()

	driver.healthcheck, err = startHealthcheck(ctx, config)
	if err != nil {
		_ = driver.Shutdown(klog.FromContext(ctx))
		return nil, fmt.Errorf("start healthcheck: %w", err)
	}
	if featuregates.Enabled(featuregates.HAMivNPUCore) && config.flags.metricsBindAddress != "" {
		driver.metrics, err = startMetrics(ctx, config, state)
		if err != nil {
			_ = driver.Shutdown(klog.FromContext(ctx))
			return nil, fmt.Errorf("start metrics: %w", err)
		}
	}

	return driver, nil
}

func (d *driver) Shutdown(logger klog.Logger) error {
	var metricsErr error
	if d.metrics != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		metricsErr = d.metrics.Close(ctx)
		cancel()
	}
	if d.healthcheck != nil {
		d.healthcheck.Stop(logger)
	}
	if d.helper != nil {
		d.helper.Stop()
	}
	return metricsErr
}

func (d *driver) PrepareResourceClaims(ctx context.Context, claims []*resourceapi.ResourceClaim) (map[types.UID]kubeletplugin.PrepareResult, error) {
	klog.Infof("PrepareResourceClaims is called: number of claims: %d", len(claims))
	result := make(map[types.UID]kubeletplugin.PrepareResult)

	states := d.state.PrepareClaims(claims)
	for _, claim := range claims {
		result[claim.UID] = d.prepareResult(claim, states[string(claim.UID)])
	}

	// After preparing resources, sync allocatable devices again and publish.
	// This handles vNPU dynamic slice changes.
	d.syncAllocatable()

	return result, nil
}

func (d *driver) prepareResult(claim *resourceapi.ResourceClaim, state PrepareResult) kubeletplugin.PrepareResult {
	if state.Err != nil {
		return kubeletplugin.PrepareResult{
			Err: fmt.Errorf("error preparing devices for claim %v: %w", claim.UID, state.Err),
		}
	}
	var prepared []kubeletplugin.Device
	for _, preparedPB := range state.Devices {
		prepared = append(prepared, kubeletplugin.Device{
			Requests:     preparedPB.GetRequestNames(),
			PoolName:     preparedPB.GetPoolName(),
			DeviceName:   preparedPB.GetDeviceName(),
			CDIDeviceIDs: preparedPB.GetCDIDeviceIDs(),
		})
	}

	klog.Infof("Returning newly prepared devices for claim '%v': %v", claim.UID, prepared)
	return kubeletplugin.PrepareResult{Devices: prepared}
}

func (d *driver) UnprepareResourceClaims(ctx context.Context, claims []kubeletplugin.NamespacedObject) (map[types.UID]error, error) {
	klog.Infof("UnprepareResourceClaims is called: number of claims: %d", len(claims))
	result := make(map[types.UID]error)

	claimUIDs := make([]string, 0, len(claims))
	for _, claim := range claims {
		claimUIDs = append(claimUIDs, string(claim.UID))
	}
	errs := d.state.UnprepareClaims(claimUIDs)
	for _, claim := range claims {
		if err := errs[string(claim.UID)]; err != nil {
			result[claim.UID] = fmt.Errorf("error unpreparing devices for claim %v: %w", claim.UID, err)
			continue
		}
		result[claim.UID] = nil
	}

	// After unpreparing resources, sync allocatable devices again and publish.
	d.syncAllocatable()

	return result, nil
}

func (d *driver) HandleError(ctx context.Context, err error, msg string) {
	utilruntime.HandleErrorWithContext(ctx, err, msg)
	if !errors.Is(err, kubeletplugin.ErrRecoverable) && d.cancelCtx != nil {
		d.cancelCtx(fmt.Errorf("fatal background error: %w", err))
	}
}

func (d *driver) syncAllocatable() {
	d.state.Lock()
	// Clean up allocatable devices that are no longer available.
	deviceNames := d.getAvailableDeviceNames()
	availableMap := make(map[string]struct{}, len(deviceNames))
	for _, name := range deviceNames {
		availableMap[name] = struct{}{}
	}
	for k := range d.state.allocatable {
		if _, ok := availableMap[k]; !ok {
			delete(d.state.allocatable, k)
		}
	}

	// Publish updated allocatable resources.
	devices := make([]resourceapi.Device, 0, len(d.state.allocatable))
	for device := range maps.Values(d.state.allocatable) {
		devices = append(devices, *device.DeepCopy())
	}
	d.state.Unlock()

	resources := resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			d.nodeName: {
				Slices: []resourceslice.Slice{
					{
						Devices: devices,
					},
				},
			},
		},
	}

	if err := d.helper.PublishResources(context.Background(), resources); err != nil {
		klog.Errorf("Unable to publish allocatable resources: %v", err)
	}
}

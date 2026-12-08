package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1"
	"k8s.io/utils/ptr"

	"github.com/Project-HAMi/hami-dra-driver/pkg/consts"

	configapi "github.com/Project-HAMi/hami-dra-driver/api/project-hami.io/resource/npu/v1alpha1"
	"github.com/Project-HAMi/hami-dra-driver/pkg/bootid"
	"github.com/Project-HAMi/hami-dra-driver/pkg/featuregates"
	"github.com/Project-HAMi/hami-dra-driver/pkg/npuutil"

	"k8s.io/apimachinery/pkg/api/errors"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

type (
	AllocatableDevices         map[string]resourceapi.Device
	PreparedDevices            []*PreparedDevice
	PreparedClaims             map[string]PreparedDevices
	PerDeviceCDIContainerEdits map[string]*cdiapi.ContainerEdits
)

const (
	defaultLibvNPUHostPath                                   = consts.CoreHostRoot
	libvNPULocalShmemContainerPath                           = "/hami-vnpu-shmem"
	libvNPULocalShmemFileName                                = "vnpu_local_shmem"
	physicalIDAttributeName        resourceapi.QualifiedName = consts.DeviceAttributePhysicalID
)

type OpaqueDeviceConfig struct {
	Requests []string
	Config   runtime.Object
}

type VNPUTemplateAttribute struct {
	AICORE int
	Memory int
}

type VNPUTemplate struct {
	Name       string
	Attributes VNPUTemplateAttribute
}

type VNPUSlice struct {
	SliceID      string
	TemplateName string
	Allocated    bool
	Type         string
}

type PhysicalNPUState struct {
	DeviceName       string
	PhysicalDeviceID string
	LogicID          int32
	PhyID            int32
	UUID             string
	ModelName        string
	AvailableSlices  []*VNPUSlice
	AllocatedSlices  []*VNPUSlice
	SupportTemplates map[string]*VNPUTemplate
	NextSliceIndex   int
}

type DeviceUpdateCallback func(deviceName string, physicalNpu *PhysicalNPUState)

type VNPUManager struct {
	sync.RWMutex
	PhysicalNPUs         map[string]*PhysicalNPUState
	Templates            map[string]*VNPUTemplate
	deviceUpdateCallback DeviceUpdateCallback
}

func (m *VNPUManager) SetDeviceUpdateCallback(callback DeviceUpdateCallback) {
	m.Lock()
	defer m.Unlock()
	m.deviceUpdateCallback = callback
}

type PreparedDevice struct {
	drapbv1.Device
	ContainerEdits *cdiapi.ContainerEdits
}

func (pds PreparedDevices) GetDevices() []*drapbv1.Device {
	var devices []*drapbv1.Device
	for _, pd := range pds {
		devices = append(devices, &pd.Device)
	}
	return devices
}

type DeviceState struct {
	sync.Mutex
	nextClaimGeneration uint64
	monitorGenerations  sync.Map // Claim UID -> uint64; readers never wait for lifecycle I/O.
	prepared            PreparedClaims
	manager             *AscendManager
	cdi                 *CDIHandler
	allocatable         AllocatableDevices
	checkpoints         checkpointStore
	vnpuManager         *VNPUManager
	libvNPUHostPath     string
}

// setPreparedClaims publishes durable state under the state lock (or at startup).
// An existing Claim keeps its token; removal and re-Prepare start a new lifetime.
func (s *DeviceState) setPreparedClaims(claims PreparedClaims) {
	for uid := range s.prepared {
		if claims[uid] == nil {
			s.monitorGenerations.Delete(uid)
		}
	}
	for uid, devices := range claims {
		if devices != nil && s.prepared[uid] == nil {
			s.nextClaimGeneration++
			s.monitorGenerations.Store(uid, s.nextClaimGeneration)
		}
	}
	s.prepared = claims
}

func NewDeviceState(config *Config) (*DeviceState, error) {
	manager, err := NewAscendManager()
	if err != nil {
		return nil, err
	}
	allocatable, vnpuManager, err := enumerateAllPossibleDevices(manager)
	if err != nil {
		return nil, fmt.Errorf("error enumerating all possible devices: %v", err)
	}

	cdi, err := NewCDIHandler(config)
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI handler: %v", err)
	}

	err = cdi.CreateCommonSpecFile()
	if err != nil {
		return nil, fmt.Errorf("unable to create CDI spec file for common edits: %v", err)
	}

	checkpoints, err := newCheckpointStore(config.DriverPluginPath())
	if err != nil {
		return nil, err
	}

	state := &DeviceState{
		manager:         manager,
		cdi:             cdi,
		allocatable:     allocatable,
		checkpoints:     checkpoints,
		vnpuManager:     vnpuManager,
		libvNPUHostPath: defaultLibvNPUHostPath,
	}

	if vnpuManager != nil {
		vnpuManager.SetDeviceUpdateCallback(func(deviceName string, physicalNpu *PhysicalNPUState) {
			if added := state.UpdateAllocatableDevice(deviceName, physicalNpu); added {
				log.Printf("Added new device %s to allocatable devices", deviceName)
			}
		})
	}

	currentBootID, err := bootid.GetCurrentBootID()
	if err != nil {
		return nil, fmt.Errorf("read node boot id: %w", err)
	}

	if _, err := os.Stat(filepath.Join(config.DriverPluginPath(), DriverPluginCheckpointFile)); err == nil {
		checkpoint, err := state.getCheckpoint()
		if err != nil {
			return nil, fmt.Errorf("restore prepared claims: %w", err)
		}

		switch action, storedBootID := reconcileCheckpoint(checkpoint.NodeBootID, currentBootID); action {
		case checkpointKeep:
			// Same boot: checkpoint is valid, restore prepared claims.
			state.setPreparedClaims(checkpoint.PreparedClaims)
			if vnpuManager != nil {
				if err := CreatePredefinedDeviceClasses(vnpuManager); err != nil {
					log.Printf("Failed to create predefined DeviceClasses: %v", err)
				}
			}
			return state, nil
		case checkpointInjectBootID:
			// Legacy checkpoint without a boot ID: inject the current one and
			// keep the prepared claims.
			log.Printf("Existing checkpoint has no boot ID, injecting current %q", currentBootID)
			checkpoint.NodeBootID = currentBootID
			if err := state.putCheckpoint(checkpoint); err != nil {
				return nil, fmt.Errorf("unable to update checkpoint with boot id: %v", err)
			}
			state.setPreparedClaims(checkpoint.PreparedClaims)
			if vnpuManager != nil {
				if err := CreatePredefinedDeviceClasses(vnpuManager); err != nil {
					log.Printf("Failed to create predefined DeviceClasses: %v", err)
				}
			}
			return state, nil
		case checkpointInvalidate:
			// Different boot: node rebooted, CDI specs are gone. Invalidate the
			// checkpoint and fall through to create a fresh empty one.
			log.Printf("Invalidating checkpoint: stored boot ID %q != current %q", storedBootID, currentBootID)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("unable to stat checkpoint: %v", err)
	}

	checkpoint := newCheckpointState()
	checkpoint.NodeBootID = currentBootID
	if err := state.putCheckpoint(checkpoint); err != nil {
		return nil, fmt.Errorf("unable to sync to checkpoint: %v", err)
	}
	state.setPreparedClaims(checkpoint.PreparedClaims)
	if vnpuManager != nil {
		go func() {
			if err := CreatePredefinedDeviceClasses(vnpuManager); err != nil {
				log.Printf("Failed to create predefined DeviceClasses: %v", err)
			}
		}()
	}
	return state, nil
}

// PrepareResult is the outcome of preparing one claim.
type PrepareResult struct {
	Devices []*drapbv1.Device
	Err     error
}

func (s *DeviceState) Prepare(claim *resourceapi.ResourceClaim) ([]*drapbv1.Device, error) {
	r := s.PrepareClaims([]*resourceapi.ResourceClaim{claim})[string(claim.UID)]
	return r.Devices, r.Err
}

// PrepareClaims prepares the claims of one kubelet call and records the newly
// prepared ones with a single checkpoint write. If that write fails, all of
// them are rolled back and fail.
func (s *DeviceState) PrepareClaims(claims []*resourceapi.ResourceClaim) map[string]PrepareResult {
	s.Lock()
	defer s.Unlock()

	results := make(map[string]PrepareResult, len(claims))
	checkpoint, err := s.getCheckpoint()
	if err != nil {
		for _, claim := range claims {
			results[string(claim.UID)] = PrepareResult{Err: fmt.Errorf("unable to sync from checkpoint: %v", err)}
		}
		return results
	}
	preparedClaims := checkpoint.PreparedClaims

	var added []string
	for _, claim := range claims {
		claimUID := string(claim.UID)
		existing := preparedClaims[claimUID] != nil
		devices, err := s.prepareClaim(preparedClaims, claim)
		results[claimUID] = PrepareResult{Devices: devices, Err: err}
		if err == nil && !existing {
			added = append(added, claimUID)
		}
	}
	if len(added) == 0 {
		s.setPreparedClaims(preparedClaims)
		return results
	}

	if err := s.putCheckpoint(checkpoint); err != nil {
		for _, claimUID := range added {
			preparedDevices := preparedClaims[claimUID]
			delete(preparedClaims, claimUID)
			cdiErr := s.cdi.DeleteClaimSpecFile(claimUID)
			unprepareErr := s.unprepareDevices(claimUID, preparedDevices)
			if featuregates.Enabled(featuregates.HAMivNPUCore) {
				_ = s.removeLibvNPUClaimLocalShmemDir(claimUID)
			}
			if cdiErr != nil || unprepareErr != nil {
				results[claimUID] = PrepareResult{Err: fmt.Errorf(
					"unable to sync to checkpoint: %v; rollback CDI: %v; rollback devices: %v",
					err,
					cdiErr,
					unprepareErr,
				)}
				continue
			}
			results[claimUID] = PrepareResult{Err: fmt.Errorf("unable to sync to checkpoint: %v", err)}
		}
		return results
	}
	s.setPreparedClaims(preparedClaims)
	return results
}

// prepareClaim prepares one claim and adds it to preparedClaims without
// writing the checkpoint. On error nothing is left behind.
func (s *DeviceState) prepareClaim(preparedClaims PreparedClaims, claim *resourceapi.ResourceClaim) ([]*drapbv1.Device, error) {
	claimUID := string(claim.UID)

	if preparedClaims[claimUID] != nil {
		if featuregates.Enabled(featuregates.HAMivNPUCore) {
			if _, ok := preparedCoreQuota(preparedClaims[claimUID]); !ok {
				return nil, fmt.Errorf("claim %s has incompatible prepared core configuration; stop its workload and Unprepare before preparing again", claimUID)
			}
			if _, err := s.ensureLibvNPUClaimLocalShmemDir(claimUID); err != nil {
				return nil, err
			}
		}
		// The checkpoint outlives CDI specs across some restarts, so the
		// cached device IDs are only usable once the spec file is back.
		if err := s.cdi.EnsureClaimSpecFile(claimUID, preparedClaims[claimUID]); err != nil {
			return nil, fmt.Errorf("unable to ensure CDI spec file for claim: %v", err)
		}
		return preparedClaims[claimUID].GetDevices(), nil
	}

	localShmemDir := ""
	keepLocalShmemDir := false
	if featuregates.Enabled(featuregates.HAMivNPUCore) {
		claimLocalShmemDir, ensureErr := s.ensureLibvNPUClaimLocalShmemDir(claimUID)
		if ensureErr != nil {
			return nil, ensureErr
		}
		localShmemDir = claimLocalShmemDir
		defer func() {
			if !keepLocalShmemDir {
				_ = s.removeLibvNPUClaimLocalShmemDir(claimUID)
			}
		}()
	}

	preparedDevices, err := s.prepareDevices(claim, localShmemDir)
	if err != nil {
		return nil, fmt.Errorf("prepare failed: %v", err)
	}

	if err = s.cdi.CreateClaimSpecFile(claimUID, preparedDevices); err != nil {
		if rollbackErr := s.unprepareDevices(claimUID, preparedDevices); rollbackErr != nil {
			return nil, fmt.Errorf(
				"unable to create CDI spec file for claim: %v; unable to roll back prepared devices: %v",
				err,
				rollbackErr,
			)
		}
		return nil, fmt.Errorf("unable to create CDI spec file for claim: %v", err)
	}

	preparedClaims[claimUID] = preparedDevices
	keepLocalShmemDir = true
	return preparedDevices.GetDevices(), nil
}

func (s *DeviceState) Unprepare(claimUID string) error {
	return s.UnprepareClaims([]string{claimUID})[claimUID]
}

// UnprepareClaims unprepares the claims of one kubelet call and removes them
// from the checkpoint with a single write.
func (s *DeviceState) UnprepareClaims(claimUIDs []string) map[string]error {
	s.Lock()
	defer s.Unlock()

	results := make(map[string]error, len(claimUIDs))
	checkpoint, err := s.getCheckpoint()
	if err != nil {
		for _, claimUID := range claimUIDs {
			results[claimUID] = fmt.Errorf("unable to sync from checkpoint: %v", err)
		}
		return results
	}
	preparedClaims := checkpoint.PreparedClaims

	var removed []string
	for _, claimUID := range claimUIDs {
		if preparedClaims[claimUID] == nil {
			results[claimUID] = nil
			continue
		}
		if err := s.unprepareDevices(claimUID, preparedClaims[claimUID]); err != nil {
			results[claimUID] = fmt.Errorf("unprepare failed: %v", err)
			continue
		}
		if err := s.cdi.DeleteClaimSpecFile(claimUID); err != nil {
			results[claimUID] = fmt.Errorf("unable to delete CDI spec file for claim: %v", err)
			continue
		}
		delete(preparedClaims, claimUID)
		removed = append(removed, claimUID)
	}
	if len(removed) > 0 {
		if err := s.putCheckpoint(checkpoint); err != nil {
			for _, claimUID := range removed {
				results[claimUID] = fmt.Errorf("unable to sync to checkpoint: %v", err)
			}
			return results
		}
	}
	s.setPreparedClaims(preparedClaims)

	if featuregates.Enabled(featuregates.HAMivNPUCore) {
		for _, claimUID := range claimUIDs {
			if results[claimUID] == nil {
				results[claimUID] = s.removeLibvNPUClaimLocalShmemDir(claimUID)
			}
		}
	}
	return results
}

func (s *DeviceState) prepareDevices(claim *resourceapi.ResourceClaim, localShmemDir string) (PreparedDevices, error) {
	if claim.Status.Allocation == nil {
		return nil, fmt.Errorf("claim not yet allocated")
	}

	// Retrieve the full set of device configs for the driver.
	configs, err := GetOpaqueDeviceConfigs(
		configapi.Decoder,
		consts.DriverName,
		claim.Status.Allocation.Devices.Config,
	)
	if err != nil {
		return nil, fmt.Errorf("error getting opaque device configs: %v", err)
	}

	// Add the default GPU Config to the front of the config list with the
	// lowest precedence. This guarantees there will be at least one config in
	// the list with len(Requests) == 0 for the lookup below.
	configs = slices.Insert(configs, 0, &OpaqueDeviceConfig{
		Requests: []string{},
		Config:   configapi.DefaultNpuConfig(),
	})

	// Look through the configs and figure out which one will be applied to
	// each device allocation result based on their order of precedence.
	configResultsMap := make(map[runtime.Object][]*resourceapi.DeviceRequestAllocationResult)
	for _, result := range claim.Status.Allocation.Devices.Results {
		origDevice := result.Device

		// In libvnpu mode, runtime sharing is handled by consumable capacity
		// and CDI edits, so no physical vNPU slice is allocated.
		if !featuregates.Enabled(featuregates.HAMivNPUCore) && s.vnpuManager != nil {
			if err := s.allocateVNPUSlice(&result, configs, origDevice); err != nil {
				log.Printf("Warning: failed to allocate vNPU slice: %v, attempting to use full card allocation", err)
			}
		}

		if _, ok := s.allocatable[origDevice]; !ok {
			return nil, fmt.Errorf("requested NPU is not allocatable: %v", origDevice)
		}
		// Find matching config
		for _, c := range slices.Backward(configs) {
			if len(c.Requests) == 0 || slices.Contains(c.Requests, result.Request) {
				configResultsMap[c.Config] = append(configResultsMap[c.Config], &result)
				break
			}
		}
	}

	// Normalize, validate, and apply all configs associated with devices that
	// need to be prepared. Track container edits generated from applying the
	// config to the set of device allocation results.
	perDeviceCDIContainerEdits := make(PerDeviceCDIContainerEdits)
	for c, results := range configResultsMap {
		// Cast the opaque config to a NpuConfig
		var config *configapi.NpuConfig
		switch castConfig := c.(type) {
		case *configapi.NpuConfig:
			config = castConfig
		default:
			return nil, fmt.Errorf("runtime object is not a regognized configuration")
		}

		// Normalize the config to set any implied defaults.
		if err := config.Normalize(); err != nil {
			return nil, fmt.Errorf("error normalizing GPU config: %w", err)
		}

		// Validate the config to ensure its integrity.
		if err := config.Validate(); err != nil {
			return nil, fmt.Errorf("error validating GPU config: %w", err)
		}

		// Apply the config to the list of results associated with it.
		containerEdits, err := s.applyConfig(config, results, localShmemDir)
		if err != nil {
			return nil, fmt.Errorf("error applying GPU config: %w", err)
		}

		// Merge any new container edits with the overall per device map.
		for k, v := range containerEdits {
			perDeviceCDIContainerEdits[k] = v
		}
	}

	// Walk through each config and its associated device allocation results
	// and construct the list of prepared devices to return.
	var preparedDevices PreparedDevices
	for _, results := range configResultsMap {
		for _, result := range results {
			device := &PreparedDevice{
				Device: drapbv1.Device{
					RequestNames: []string{result.Request},
					PoolName:     result.Pool,
					DeviceName:   result.Device,
					CDIDeviceIDs: s.cdi.GetClaimDevices(string(claim.UID), []string{result.Device}),
				},
				ContainerEdits: perDeviceCDIContainerEdits[result.Device],
			}
			preparedDevices = append(preparedDevices, device)
		}
	}

	return preparedDevices, nil
}

// allocateVNPUSlice tries to allocate a vNPU slice based on user requirements
func (s *DeviceState) allocateVNPUSlice(
	result *resourceapi.DeviceRequestAllocationResult,
	configs []*OpaqueDeviceConfig,
	origDevice string,
) error {
	var requestedAICore, requestedMemory int
	var templateName string
	for _, oc := range configs {
		if gpuConfig, ok := oc.Config.(*configapi.NpuConfig); ok {
			if gpuConfig.VNPUSpec != nil && gpuConfig.VNPUSpec.TemplateName != "" {
				templateName = gpuConfig.VNPUSpec.TemplateName
				if tpl, found := s.vnpuManager.Template(templateName); found {
					requestedAICore = tpl.Attributes.AICORE
					requestedMemory = tpl.Attributes.Memory
					log.Printf("Obtained resource requirements from template %s: AICORE=%d, Memory=%dGB",
						templateName, requestedAICore, requestedMemory)
					break
				}
			}
		}
	}
	slice, err := s.vnpuManager.AllocateSlice(origDevice, requestedAICore, requestedMemory)
	if err != nil {
		return err
	}
	result.Device = slice.SliceID
	log.Printf("Successfully allocated vNPU slice for device %s: %s (template: %s, AICORE: %d, Memory: %dGB)",
		origDevice, slice.SliceID, templateName, requestedAICore, requestedMemory)
	return nil
}

// unprepareDevices reclaims devices under the specified ClaimUID
func (s *DeviceState) unprepareDevices(claimUID string, devices PreparedDevices) error {
	log.Printf("Starting to release devices, claimUID: %s", claimUID)
	if featuregates.Enabled(featuregates.HAMivNPUCore) || s.vnpuManager == nil {
		return nil
	}
	for _, dev := range devices {
		if err := s.vnpuManager.ReleaseSlice(dev.DeviceName); err != nil {
			log.Printf("Warning: failed to release vNPU slice %s: %v", dev.DeviceName, err)
		} else {
			log.Printf("Successfully released vNPU slice: %s", dev.DeviceName)
		}
	}
	return nil
}

// applyConfig applies a configuration to a set of device allocation results.
//
// For the Ascend NPU driver this means emitting environment variables that
// describe the selected sharing strategy and, for vNPU slices, the slice
// specification. The Ascend runtime performs the actual hardware-level
// configuration based on these values and the allocated device.
func (s *DeviceState) applyConfig(
	config *configapi.NpuConfig,
	results []*resourceapi.DeviceRequestAllocationResult,
	localShmemDir string,
) (PerDeviceCDIContainerEdits, error) {
	perDeviceEdits := make(PerDeviceCDIContainerEdits)

	if featuregates.Enabled(featuregates.HAMivNPUCore) {
		return s.applyLibvNPUConfig(results, localShmemDir)
	}

	for _, result := range results {
		envs, err := s.buildBaseEnv(result.Device)
		if err != nil {
			return nil, err
		}
		if s.vnpuManager != nil {
			envs = s.addVNPUEnvIfSlice(envs, result.Device)
		}
		envs = addSharingStrategyEnv(envs, config, result.Device)
		edits := &cdispec.ContainerEdits{Env: envs}
		perDeviceEdits[result.Device] = &cdiapi.ContainerEdits{ContainerEdits: edits}
	}
	return perDeviceEdits, nil
}

func (s *DeviceState) applyLibvNPUConfig(
	results []*resourceapi.DeviceRequestAllocationResult,
	localShmemDir string,
) (PerDeviceCDIContainerEdits, error) {
	perDeviceEdits := make(PerDeviceCDIContainerEdits)
	if len(results) == 0 {
		return perDeviceEdits, nil
	}
	if err := validateAllocationResultForLibvNPU(results); err != nil {
		return perDeviceEdits, err
	}

	allocatedDeviceIDs := make([]string, 0, len(results))
	for _, result := range results {
		deviceID, err := s.visibleDeviceID(result.Device)
		if err != nil {
			return perDeviceEdits, err
		}
		allocatedDeviceIDs = append(allocatedDeviceIDs, deviceID)
	}

	memoryBytes, err := s.libvNPUCapacityValue(
		results[0],
		resourceapi.QualifiedName(consts.DeviceCapacityMemory),
		resourceapi.QualifiedName(DriverDomain+consts.DeviceCapacityMemory),
	)
	if err != nil {
		return perDeviceEdits, err
	}
	priority, err := s.libvNPUCapacityValue(
		results[0],
		resourceapi.QualifiedName(consts.DeviceCapacityCores),
		resourceapi.QualifiedName(DriverDomain+"aicore"),
		resourceapi.QualifiedName("aicore"),
		resourceapi.QualifiedName(DriverDomain+consts.DeviceCapacityCores),
	)
	if err != nil {
		return perDeviceEdits, err
	}

	edits := &cdispec.ContainerEdits{
		Env: []string{
			fmt.Sprintf("ASCEND_VISIBLE_DEVICES=%s", strings.Join(allocatedDeviceIDs, ",")),
		},
	}
	libvNPUEdits, err := buildLibvNPUCDIContainerEdits(
		memoryBytes,
		priority,
		localShmemDir,
	)
	if err != nil {
		return perDeviceEdits, err
	}
	mergeContainerEdits(edits, libvNPUEdits)

	sharedEdits := &cdiapi.ContainerEdits{ContainerEdits: edits}
	perDeviceEdits[results[0].Device] = sharedEdits
	for _, result := range results[1:] {
		perDeviceEdits[result.Device] = &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{}}
	}
	return perDeviceEdits, nil
}

func (s *DeviceState) visibleDeviceID(deviceName string) (string, error) {
	device, ok := s.allocatable[deviceName]
	if !ok {
		return "", fmt.Errorf("NPU device %q is not allocatable", deviceName)
	}
	physicalID, ok := device.Attributes[physicalIDAttributeName]
	if !ok || physicalID.IntValue == nil {
		return "", fmt.Errorf("NPU device %q is missing physical ID attribute %q", deviceName, physicalIDAttributeName)
	}
	if *physicalID.IntValue < 0 {
		return "", fmt.Errorf("NPU device %q has invalid physical ID %d", deviceName, *physicalID.IntValue)
	}
	return strconv.FormatInt(*physicalID.IntValue, 10), nil
}

func (s *DeviceState) libvNPUCapacityValue(
	result *resourceapi.DeviceRequestAllocationResult,
	names ...resourceapi.QualifiedName,
) (int64, error) {
	if value, found, err := quantityValue(result.ConsumedCapacity, names...); found || err != nil {
		return value, err
	}
	if device, ok := s.allocatable[result.Device]; ok {
		capacity := make(map[resourceapi.QualifiedName]resource.Quantity, len(device.Capacity))
		for name, value := range device.Capacity {
			capacity[name] = value.Value
		}
		if value, found, err := quantityValue(capacity, names...); found || err != nil {
			return value, err
		}
	}
	return 0, fmt.Errorf("missing consumed capacity %v for device %s", names, result.Device)
}

func quantityValue(capacity map[resourceapi.QualifiedName]resource.Quantity, names ...resourceapi.QualifiedName) (int64, bool, error) {
	for _, name := range names {
		quantity, ok := capacity[name]
		if !ok {
			continue
		}
		value, ok := quantity.AsInt64()
		if !ok {
			return 0, true, fmt.Errorf("capacity %s=%s cannot be represented as int64", name, quantity.String())
		}
		return value, true, nil
	}
	return 0, false, nil
}

func validateAllocationResultForLibvNPU(results []*resourceapi.DeviceRequestAllocationResult) error {
	capacityMap := map[resourceapi.QualifiedName]resource.Quantity{}
	for _, result := range results {
		for name, quantity := range result.ConsumedCapacity {
			if capacity, exists := capacityMap[name]; exists {
				if !quantity.Equal(capacity) {
					return fmt.Errorf("invalid capacity %s for %s: capacities must be same across devices currently", name, result.Device)
				}
			} else {
				capacityMap[name] = quantity
			}
		}
	}
	return nil
}

func buildLibvNPUCDIContainerEdits(
	memoryBytes, priority int64,
	localShmemDir string,
) (*cdispec.ContainerEdits, error) {
	if memoryBytes <= 0 || memoryBytes%(1024*1024) != 0 || priority < 1 || priority > 100 {
		return nil, fmt.Errorf("core requires a positive whole-MiB quota and cores in [1,100]")
	}
	if localShmemDir == "" {
		return nil, fmt.Errorf("local vNPU shared-memory directory is empty")
	}
	var mounts []*cdispec.Mount
	driverPaths := []string{
		"/etc/ascend_install.info",
		"/usr/local/Ascend/driver/lib64/driver",
		"/usr/local/Ascend/driver/version.info",
	}
	for _, path := range driverPaths {
		mounts = append(mounts, &cdispec.Mount{
			HostPath:      path,
			ContainerPath: path,
			Options:       []string{"ro", "bind"},
		})
	}
	mounts = append(mounts, &cdispec.Mount{
		HostPath:      consts.CoreRuntimePath,
		ContainerPath: "/hami-vnpu-core",
		Options:       []string{"ro", "bind"},
	})
	mounts = append(mounts, &cdispec.Mount{
		HostPath:      consts.CoreRuntimePath + "/ld.so.preload",
		ContainerPath: "/etc/ld.so.preload",
		Options:       []string{"ro", "bind"},
	})
	mounts = append(mounts, &cdispec.Mount{
		HostPath:      "/usr/local/hami-shared-region",
		ContainerPath: "/hami-shared-region",
		Options:       []string{"rw", "nosuid", "nodev", "bind"},
	})
	mounts = append(mounts, &cdispec.Mount{
		HostPath:      localShmemDir,
		ContainerPath: libvNPULocalShmemContainerPath,
		Options:       []string{"rw", "nosuid", "nodev", "bind"},
	})
	return &cdispec.ContainerEdits{
		Env: []string{
			fmt.Sprintf("NPU_MEMORY_LIMIT_MB=%d", memoryBytes/1024/1024),
			fmt.Sprintf("NPU_COMPUTE_LIMIT=%d", priority),
			"NPU_SCHED_POLICY=dynamic",
			"NPU_GLOBAL_SHM_PATH=/hami-shared-region/global_registry",
			fmt.Sprintf(
				"NPU_LOCAL_SHM_PATH=%s/%s",
				libvNPULocalShmemContainerPath,
				libvNPULocalShmemFileName,
			),
		},
		Mounts: mounts,
	}, nil
}

func (s *DeviceState) libvNPUClaimLocalShmemDir(claimUID string) (string, error) {
	if claimUID == "" ||
		claimUID == "." ||
		claimUID == ".." ||
		filepath.Base(claimUID) != claimUID ||
		strings.ContainsAny(claimUID, `/\`) {
		return "", fmt.Errorf("invalid claim UID %q", claimUID)
	}
	basePath := s.libvNPUHostPath
	if basePath == "" {
		basePath = defaultLibvNPUHostPath
	}
	return filepath.Join(basePath, "containers", claimUID), nil
}

func (s *DeviceState) ensureLibvNPUClaimLocalShmemDir(claimUID string) (string, error) {
	path, err := s.libvNPUClaimLocalShmemDir(claimUID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(path, 0o777); err != nil {
		return "", fmt.Errorf("create local vNPU shared-memory directory %q: %w", path, err)
	}
	if err := os.Chmod(path, 0o777); err != nil {
		return "", fmt.Errorf("set permissions on local vNPU shared-memory directory %q: %w", path, err)
	}
	return path, nil
}

func (s *DeviceState) removeLibvNPUClaimLocalShmemDir(claimUID string) error {
	path, err := s.libvNPUClaimLocalShmemDir(claimUID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove local vNPU shared-memory directory %q: %w", path, err)
	}
	return nil
}

func mergeContainerEdits(dst, src *cdispec.ContainerEdits) {
	dst.Env = append(dst.Env, src.Env...)
	dst.DeviceNodes = append(dst.DeviceNodes, src.DeviceNodes...)
	dst.Hooks = append(dst.Hooks, src.Hooks...)
	dst.Mounts = append(dst.Mounts, src.Mounts...)
}

// buildBaseEnv constructs basic environment variables such as ASCEND_VISIBLE_DEVICES.
func (s *DeviceState) buildBaseEnv(deviceName string) ([]string, error) {
	physicalID, err := s.visibleDeviceID(deviceName)
	if err != nil {
		return nil, err
	}
	return []string{
		fmt.Sprintf("ASCEND_VISIBLE_DEVICES=%s", physicalID),
	}, nil
}

// addVNPUEnvIfSlice adds ASCEND_VNPU_SPECS if it is a slice format npu-x-y.
func (s *DeviceState) addVNPUEnvIfSlice(envs []string, deviceID string) []string {
	dn, err := npuutil.ParseDeviceName(deviceID)
	if err != nil || !dn.IsSlice() {
		return envs
	}
	vnpuSpec, err := s.vnpuManager.GetVNPUSpecsEnv(deviceID)
	if err != nil {
		log.Printf("Warning: failed to get vNPU specs: %v", err)
		return envs
	}
	if vnpuSpec != "" {
		envs = append(envs, fmt.Sprintf("ASCEND_VNPU_SPECS=%s", vnpuSpec))
		log.Printf("Set vNPU specs for device %s: %s", deviceID, vnpuSpec)
	}
	return envs
}

// addSharingStrategyEnv adds environment variables for the sharing strategy
func addSharingStrategyEnv(envs []string, config *configapi.NpuConfig, deviceName string) []string {
	if config.Sharing == nil {
		return envs
	}
	dn, err := npuutil.ParseDeviceName(deviceName)
	if err != nil {
		log.Printf("Warning: invalid NPU device name %q for sharing strategy env: %v", deviceName, err)
		return envs
	}
	suffix := dn.EnvSuffix()
	envs = append(envs, fmt.Sprintf("NPU_DEVICE_%s_SHARING_STRATEGY=%s", suffix, config.Sharing.Strategy))
	switch {
	case config.Sharing.IsTimeSlicing():
		tsconfig, _ := config.Sharing.GetTimeSlicingConfig()
		if tsconfig != nil {
			envs = append(envs, fmt.Sprintf("NPU_DEVICE_%s_TIMESLICE_INTERVAL=%v", suffix, tsconfig.Interval))
		}
	case config.Sharing.IsSpacePartitioning():
		spconfig, _ := config.Sharing.GetSpacePartitioningConfig()
		if spconfig != nil {
			envs = append(envs, fmt.Sprintf("NPU_DEVICE_%s_PARTITION_COUNT=%v", suffix, spconfig.PartitionCount))
		}
	}
	return envs
}

// GetOpaqueDeviceConfigs returns an ordered list of the configs contained in possibleConfigs for this driver.
//
// Configs can either come from the resource claim itself or from the device
// class associated with the request. Configs coming directly from the resource
// claim take precedence over configs coming from the device class. Moreover,
// configs found later in the list of configs attached to its source take
// precedence over configs found earlier in the list for that source.
//
// All of the configs relevant to the driver from the list of possibleConfigs
// will be returned in order of precedence (from lowest to highest). If no
// configs are found, nil is returned.
func GetOpaqueDeviceConfigs(
	decoder runtime.Decoder,
	driverName string,
	possibleConfigs []resourceapi.DeviceAllocationConfiguration,
) ([]*OpaqueDeviceConfig, error) {
	// Collect all configs in order of reverse precedence.
	var classConfigs []resourceapi.DeviceAllocationConfiguration
	var claimConfigs []resourceapi.DeviceAllocationConfiguration
	var candidateConfigs []resourceapi.DeviceAllocationConfiguration
	for _, config := range possibleConfigs {
		switch config.Source {
		case resourceapi.AllocationConfigSourceClass:
			classConfigs = append(classConfigs, config)
		case resourceapi.AllocationConfigSourceClaim:
			claimConfigs = append(claimConfigs, config)
		default:
			return nil, fmt.Errorf("invalid config source: %v", config.Source)
		}
	}
	candidateConfigs = append(candidateConfigs, classConfigs...)
	candidateConfigs = append(candidateConfigs, claimConfigs...)

	// Decode all configs that are relevant for the driver.
	var resultConfigs []*OpaqueDeviceConfig
	for _, config := range candidateConfigs {
		// If this is nil, the driver doesn't support some future API extension
		// and needs to be updated.
		if config.Opaque == nil {
			return nil, fmt.Errorf("only opaque parameters are supported by this driver")
		}

		// Configs for different drivers may have been specified because a
		// single request can be satisfied by different drivers. This is not
		// an error -- drivers must skip over other driver's configs in order
		// to support this.
		if config.Opaque.Driver != driverName {
			continue
		}

		decodedConfig, err := runtime.Decode(decoder, config.Opaque.Parameters.Raw)
		if err != nil {
			return nil, fmt.Errorf("error decoding config parameters: %w", err)
		}

		resultConfig := &OpaqueDeviceConfig{
			Requests: config.Requests,
			Config:   decodedConfig,
		}

		resultConfigs = append(resultConfigs, resultConfig)
	}

	return resultConfigs, nil
}

// AllocateSlice allocates a vNPU slice based on the requested computational resources
func (m *VNPUManager) AllocateSlice(deviceName string, requestedAICore, requestedMemory int) (*VNPUSlice, error) {
	m.Lock()
	defer m.Unlock()
	log.Printf("Attempting to allocate vNPU slice, device: %s, requirements: AICORE=%d, Memory=%dGB", deviceName, requestedAICore, requestedMemory)
	physicalNpu := m.findPhysicalNPUByAvailableSlice(deviceName)
	if physicalNpu == nil {
		return nil, fmt.Errorf("available NPU slice not found: %s", deviceName)
	}
	if requestedAICore == 0 && requestedMemory == 0 {
		return m.allocateFullCard(physicalNpu, deviceName)
	}
	return m.allocateSliceByTemplate(physicalNpu, deviceName, requestedAICore, requestedMemory)
}

func (m *VNPUManager) findPhysicalNPUByAvailableSlice(sliceID string) *PhysicalNPUState {
	for _, npu := range m.PhysicalNPUs {
		for _, slice := range npu.AvailableSlices {
			if slice.SliceID == sliceID && !slice.Allocated {
				return npu
			}
		}
	}
	return nil
}

// allocateFullCard allocates the entire card
func (m *VNPUManager) allocateFullCard(npu *PhysicalNPUState, deviceName string) (*VNPUSlice, error) {
	for i, slice := range npu.AvailableSlices {
		if slice.SliceID == deviceName && !slice.Allocated {
			slice.Allocated = true
			npu.AllocatedSlices = append(npu.AllocatedSlices, slice)
			npu.AvailableSlices = append(npu.AvailableSlices[:i], npu.AvailableSlices[i+1:]...)
			log.Printf("Successfully allocated the full physical NPU slice %s", deviceName)
			return slice, nil
		}
	}
	return nil, fmt.Errorf("the slice %s has already been allocated", deviceName)
}

// allocateSliceByTemplate allocates a vNPU slice based on template attributes
func (m *VNPUManager) allocateSliceByTemplate(
	npu *PhysicalNPUState,
	deviceName string,
	requestedAICore, requestedMemory int,
) (*VNPUSlice, error) {
	var bestTemplate *VNPUTemplate
	bestDiff := math.MaxInt32
	for _, template := range npu.SupportTemplates {
		if template.Attributes.AICORE >= requestedAICore &&
			template.Attributes.Memory >= requestedMemory {
			diff := (template.Attributes.AICORE - requestedAICore) + (template.Attributes.Memory - requestedMemory)
			if diff < bestDiff {
				bestDiff = diff
				bestTemplate = template
			}
		}
	}
	if bestTemplate == nil {
		return nil, fmt.Errorf("no partition scheme found that meets the requirements: AICORE>=%d, Memory>=%dGB", requestedAICore, requestedMemory)
	}

	var currentSlice *VNPUSlice
	var sliceIndex int
	for i, slice := range npu.AvailableSlices {
		if slice.SliceID == deviceName && !slice.Allocated {
			currentSlice = slice
			sliceIndex = i
			break
		}
	}

	if currentSlice == nil {
		return nil, fmt.Errorf("cannot find available slice %s", deviceName)
	}

	npu.AvailableSlices = append(npu.AvailableSlices[:sliceIndex], npu.AvailableSlices[sliceIndex+1:]...)

	currentSlice.TemplateName = bestTemplate.Name
	currentSlice.Allocated = true
	currentSlice.Type = "vNPU"

	npu.AllocatedSlices = append(npu.AllocatedSlices, currentSlice)

	newSliceID := fmt.Sprintf("%s%d-%d", consts.NPUPrefix, npu.LogicID, npu.NextSliceIndex)
	newSlice := &VNPUSlice{
		SliceID:      newSliceID,
		TemplateName: "",
		Allocated:    false,
		Type:         "vNPU",
	}
	npu.AvailableSlices = append(npu.AvailableSlices, newSlice)

	if m.deviceUpdateCallback != nil {
		m.deviceUpdateCallback(newSliceID, npu)
	}

	npu.NextSliceIndex++

	log.Printf("Successfully allocated vNPU slice: %s with template %s (AICORE: %d, Memory: %dGB)",
		currentSlice.SliceID, bestTemplate.Name, bestTemplate.Attributes.AICORE, bestTemplate.Attributes.Memory)
	log.Printf("Created new available slice: %s representing remaining resources", newSliceID)

	return currentSlice, nil
}

// CreatePredefinedDeviceClasses idempotently creates/updates DeviceClasses
func CreatePredefinedDeviceClasses(vnpuManager *VNPUManager) error {
	log.Printf("Starting to create predefined DeviceClasses...")
	config, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("failed to get in-cluster config: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create Kubernetes client: %v", err)
	}

	uniqueModels := make(map[string]bool)
	uniqueTemplates := make(map[string]*VNPUTemplate)

	for _, pNpu := range vnpuManager.PhysicalNPUSnapshots() {
		modelName := pNpu.ModelName
		if modelName == "" {
			modelName = "unknown"
		}
		uniqueModels[modelName] = true
		for _, tpl := range pNpu.SupportTemplates {
			key := fmt.Sprintf("aicore-%d-mem-%d", tpl.Attributes.AICORE, tpl.Attributes.Memory)
			if _, ok := uniqueTemplates[key]; !ok {
				uniqueTemplates[key] = tpl
			}
		}
	}

	// Create a full-card DeviceClass for each unique model
	for modelName := range uniqueModels {
		if err := createFullCardDeviceClass(clientset, modelName); err != nil {
			log.Printf("Failed to create/update full-card DeviceClass: %v", err)
		}
	}

	// Create the corresponding DeviceClass for each unique template and each unique model
	for _, tpl := range uniqueTemplates {
		for modelName := range uniqueModels {
			if err := createMemoryDeviceClass(clientset, modelName, tpl); err != nil {
				log.Printf("Failed to create/update Memory DeviceClass: %v", err)
			}
			if err := createAICoreDeviceClass(clientset, modelName, tpl); err != nil {
				log.Printf("Failed to create/update AICORE DeviceClass: %v", err)
			}
		}
	}

	log.Printf("Predefined DeviceClass creation completed")
	return nil
}

// createFullCardDeviceClass creates or updates a "full-card" DeviceClass
func createFullCardDeviceClass(clientset *kubernetes.Clientset, modelName string) error {
	safeModel := toSafeModelName(modelName)
	dcName := fmt.Sprintf("%s%s%s%s", consts.DeviceClassNamePrefix, safeModel, consts.DeviceClassNameSuffix, "")
	expr := fmt.Sprintf(`device.attributes["%s"].productName == "%s" && device.attributes["%s"].type == "NPU"`,
		DriverDomainName, modelName, DriverDomainName)
	return upsertDeviceClass(clientset, dcName, expr, "")
}

// createMemoryDeviceClass creates or updates a DeviceClass based on memory
func createMemoryDeviceClass(clientset *kubernetes.Clientset, modelName string, tpl *VNPUTemplate) error {
	safeModel := toSafeModelName(modelName)
	dcName := fmt.Sprintf("%s%s-mem%d%s", consts.DeviceClassNamePrefix, safeModel, tpl.Attributes.Memory, consts.DeviceClassNameSuffix)
	expr := fmt.Sprintf(`device.attributes["%s"].memory >= %d && device.attributes["%s"].productName == "%s"`,
		DriverDomainName, tpl.Attributes.Memory, DriverDomainName, modelName)
	return upsertDeviceClass(clientset, dcName, expr, tpl.Name)
}

// createAICoreDeviceClass creates or updates a DeviceClass based on AICORE
func createAICoreDeviceClass(clientset *kubernetes.Clientset, modelName string, tpl *VNPUTemplate) error {
	safeModel := toSafeModelName(modelName)
	dcName := fmt.Sprintf("%s%s-aicore%d%s", consts.DeviceClassNamePrefix, safeModel, tpl.Attributes.AICORE, consts.DeviceClassNameSuffix)
	expr := fmt.Sprintf(`device.attributes["%s"].cores >= %d && device.attributes["%s"].productName == "%s"`,
		DriverDomainName, tpl.Attributes.AICORE, DriverDomainName, modelName)
	return upsertDeviceClass(clientset, dcName, expr, tpl.Name)
}

// upsertDeviceClass idempotently creates/updates a DeviceClass
func upsertDeviceClass(clientset *kubernetes.Clientset, name, expr, tpl string) error {
	want, err := buildDeviceClass(name, expr, tpl)
	if err != nil {
		return err
	}

	got, getErr := clientset.ResourceV1().DeviceClasses().Get(
		context.TODO(), name, metav1.GetOptions{},
	)
	if errors.IsNotFound(getErr) {
		_, createErr := clientset.ResourceV1().DeviceClasses().Create(
			context.TODO(), want, metav1.CreateOptions{},
		)
		if createErr != nil {
			return fmt.Errorf("failed to create DeviceClass: %v", createErr)
		}
		log.Printf("Successfully created DeviceClass: %s", name)
		return nil
	}
	if getErr != nil {
		return fmt.Errorf("failed to get DeviceClass: %v", getErr)
	}

	if !deviceClassEquals(got, want) {
		want.ResourceVersion = got.ResourceVersion
		_, updateErr := clientset.ResourceV1().DeviceClasses().Update(
			context.TODO(), want, metav1.UpdateOptions{},
		)
		if updateErr != nil {
			return fmt.Errorf("failed to update DeviceClass: %v", updateErr)
		}
		log.Printf("Successfully updated DeviceClass: %s", name)
	}

	return nil
}

// buildDeviceClass generates the target DeviceClass
func buildDeviceClass(name, celExpression, tplName string) (*resourceapi.DeviceClass, error) {
	paramObj := map[string]interface{}{
		"apiVersion": configapi.GroupName + "/" + configapi.Version,
		"kind":       "NpuConfig",
		"vnpuSpec": map[string]interface{}{
			"templateName": tplName,
		},
	}
	raw, err := json.Marshal(paramObj)
	if err != nil {
		return nil, err
	}
	return &resourceapi.DeviceClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: resourceapi.DeviceClassSpec{
			Selectors: []resourceapi.DeviceSelector{{
				CEL: &resourceapi.CELDeviceSelector{Expression: celExpression},
			}},
			Config: []resourceapi.DeviceClassConfiguration{
				{
					DeviceConfiguration: resourceapi.DeviceConfiguration{
						Opaque: &resourceapi.OpaqueDeviceConfiguration{
							Driver: consts.DriverName,
							Parameters: runtime.RawExtension{
								Raw: raw,
							},
						},
					},
				},
			},
		},
	}, nil
}

// deviceClassEquals performs a simple comparison of the Spec fields
func deviceClassEquals(a, b *resourceapi.DeviceClass) bool {
	aSpec, _ := json.Marshal(a.Spec)
	bSpec, _ := json.Marshal(b.Spec)
	return string(aSpec) == string(bSpec)
}

// toSafeModelName removes extra characters from model and converts to lowercase
func toSafeModelName(model string) string {
	model = strings.ReplaceAll(model, " ", "-")
	model = strings.ReplaceAll(model, "/", "-")
	return strings.ToLower(model)
}

func (s *DeviceState) UpdateAllocatableDevice(deviceName string, physicalNpu *PhysicalNPUState) bool {
	_, exists := s.allocatable[deviceName]
	if exists {
		return false
	}

	sliceType := "NPU"
	for _, slice := range physicalNpu.AvailableSlices {
		if slice.SliceID == deviceName {
			sliceType = slice.Type
			break
		}
	}

	devAttributes := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		consts.DeviceAttributeIndex:       {IntValue: ptr.To(int64(physicalNpu.LogicID))},
		physicalIDAttributeName:           {IntValue: ptr.To(int64(physicalNpu.PhyID))},
		consts.DeviceAttributeUUID:        {StringValue: ptr.To(physicalNpu.UUID)},
		consts.DeviceAttributeModel:       {StringValue: ptr.To(physicalNpu.ModelName)},
		consts.DeviceAttributeProductName: {StringValue: ptr.To(physicalNpu.ModelName)},
		consts.DeviceAttributeBrand:       {StringValue: ptr.To(consts.DeviceBrandHuawei)},
		consts.DeviceAttributeType:        {StringValue: ptr.To(sliceType)},
	}

	if s.vnpuManager != nil {
		maxAICore, maxMemory := 0, 0
		for _, tpl := range physicalNpu.SupportTemplates {
			if tpl.Attributes.AICORE > maxAICore {
				maxAICore = tpl.Attributes.AICORE
			}
			if tpl.Attributes.Memory > maxMemory {
				maxMemory = tpl.Attributes.Memory
			}
		}

		devAttributes[consts.DeviceAttributeCores] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(maxAICore))}
		devAttributes[consts.DeviceAttributeMemory] = resourceapi.DeviceAttribute{IntValue: ptr.To(int64(maxMemory))}
	}

	device := resourceapi.Device{
		Name:       deviceName,
		Attributes: devAttributes,
	}

	s.allocatable[deviceName] = device
	log.Printf("Added new allocatable NPU device: %s, Type: %s, Model: %s", deviceName, sliceType, physicalNpu.ModelName)
	return true
}

// checkpointAction says what to do with an on-disk checkpoint relative to the
// current node boot ID.
type checkpointAction int

const (
	checkpointKeep checkpointAction = iota
	checkpointInjectBootID
	checkpointInvalidate
)

func reconcileCheckpoint(storedBootID, currentBootID string) (checkpointAction, string) {
	switch {
	case storedBootID == "":
		return checkpointInjectBootID, ""
	case storedBootID == currentBootID:
		return checkpointKeep, ""
	default:
		return checkpointInvalidate, storedBootID
	}
}

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Project-HAMi/hami-dra-driver/pkg/consts"

	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"
)

const (
	cdiVendor           = "k8s." + consts.DriverName
	cdiClass            = "npu"
	cdiKind             = cdiVendor + "/" + cdiClass
	cdiCommonDeviceName = "common"
	// cdiSpecSuffix spells out the spec file extension. The CDI library
	// appends ".yaml" to names without an explicit ".json"/".yaml" extension,
	// so naming it here keeps creation, lookup, and removal consistent.
	cdiSpecSuffix = ".yaml"
)

type CDIHandler struct {
	cache *cdiapi.Cache
	// specDir is the only configured spec directory, so it is also where
	// cache.WriteSpec places the specs this handler creates.
	specDir string
}

func NewCDIHandler(config *Config) (*CDIHandler, error) {
	cache, err := cdiapi.NewCache(
		cdiapi.WithSpecDirs(config.flags.cdiRoot),
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create a new CDI cache: %w", err)
	}
	handler := &CDIHandler{
		cache:   cache,
		specDir: config.flags.cdiRoot,
	}

	return handler, nil
}

func (cdi *CDIHandler) CreateCommonSpecFile() error {
	spec := &cdispec.Spec{
		Kind: cdiKind,
		Devices: []cdispec.Device{
			{
				Name: cdiCommonDeviceName,
				ContainerEdits: cdispec.ContainerEdits{
					Env: []string{
						fmt.Sprintf("KUBERNETES_NODE_NAME=%s", os.Getenv("NODE_NAME")),
						fmt.Sprintf("DRA_RESOURCE_DRIVER_NAME=%s", consts.DriverName),
					},
				},
			},
		},
	}

	minVersion, err := cdiapi.MinimumRequiredVersion(spec)
	if err != nil {
		return fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	specName, err := cdiapi.GenerateNameForTransientSpec(spec, cdiCommonDeviceName)
	if err != nil {
		return fmt.Errorf("failed to generate Spec name: %w", err)
	}

	return cdi.cache.WriteSpec(spec, specName)
}

// EnsureClaimSpecFile makes sure the claim's CDI spec file exists on disk,
// recreating it from devices when it is missing. Hitting the checkpoint in
// Prepare returns cached device IDs without preparing the claim again, but
// kubelet can only resolve them while the corresponding spec file exists.
func (cdi *CDIHandler) EnsureClaimSpecFile(claimUID string, devices PreparedDevices) error {
	specPath := cdi.claimSpecPath(claimUID)
	if _, err := os.Stat(specPath); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat CDI spec file for claim %s: %w", claimUID, err)
	}
	return cdi.CreateClaimSpecFile(claimUID, devices)
}

func (cdi *CDIHandler) claimSpecPath(claimUID string) string {
	return filepath.Join(cdi.specDir, cdi.claimSpecName(claimUID))
}

func (cdi *CDIHandler) claimSpecName(claimUID string) string {
	return cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, claimUID) + cdiSpecSuffix
}

func (cdi *CDIHandler) CreateClaimSpecFile(claimUID string, devices PreparedDevices) error {
	specName := cdi.claimSpecName(claimUID)
	var merged cdispec.ContainerEdits
	for _, d := range devices {
		merged.Env = append(merged.Env, d.ContainerEdits.Env...)
		merged.DeviceNodes = append(merged.DeviceNodes, d.ContainerEdits.DeviceNodes...)
		merged.Hooks = append(merged.Hooks, d.ContainerEdits.Hooks...)
		merged.Mounts = append(merged.Mounts, d.ContainerEdits.Mounts...)
	}

	spec := &cdispec.Spec{
		Kind: cdiKind,
		Devices: []cdispec.Device{
			{
				Name:           claimUID,
				ContainerEdits: merged,
			},
		},
	}

	minVersion, err := cdiapi.MinimumRequiredVersion(spec)
	if err != nil {
		return fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	return cdi.cache.WriteSpec(spec, specName)
}

func (cdi *CDIHandler) DeleteClaimSpecFile(claimUID string) error {
	return cdi.cache.RemoveSpec(cdi.claimSpecName(claimUID))
}

func (cdi *CDIHandler) GetClaimDevices(claimUID string, devices []string) []string {
	cdiDevices := []string{
		cdiparser.QualifiedName(cdiVendor, cdiClass, cdiCommonDeviceName),
		cdiparser.QualifiedName(cdiVendor, cdiClass, claimUID),
	}

	return cdiDevices
}

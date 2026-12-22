/*
Copyright 2019 The Machine Controller Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vsphere

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vapi/tags"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"

	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
)

const (
	metaDataTemplate = `instance-id: {{ .InstanceID}}
local-hostname: {{ .Hostname }}`

	gigaByte = (1024 * 1024 * 1024)

	// cloudInitVolumeLabel is the volume label cloud-init's NoCloud datasource looks for.
	cloudInitVolumeLabel = "cidata"
	isoBlockSize         = 2048
	isoHeadroomBytes     = 256 * 1024
)

// resolveFolder looks up the VM folder configured in the provider spec.
//
// An empty folder resolves to the datacenter's VM folder. Otherwise the folder
// is looked up via govmomi's finder, which treats a leading "/" as the
// inventory root, resolves other paths relative to the datacenter, and searches
// single names recursively. If that finds nothing, the folder is resolved
// relative to the datacenter's VM folder instead, matching how the vSphere
// Terraform provider interprets folder paths (e.g. "/a/b" means "/<dc>/vm/a/b").
//
// The returned folder always has an absolute InventoryPath, which must be used
// for subsequent lookups because govmomi resolves relative VM paths against the
// VM folder, not the datacenter.
func resolveFolder(ctx context.Context, session *Session, folder string) (*object.Folder, error) {
	if folder == "" {
		datacenterFolders, err := session.Datacenter.Folders(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get datacenter folders: %w", err)
		}
		return datacenterFolders.VmFolder, nil
	}

	found, err := session.Finder.Folder(ctx, folder)
	if err == nil {
		return found, nil
	}

	if _, ok := errors.AsType[*find.NotFoundError](err); !ok {
		return nil, err
	}

	datacenterFolders, dcErr := session.Datacenter.Folders(ctx)
	if dcErr != nil {
		return nil, fmt.Errorf("failed to get datacenter folders: %w", dcErr)
	}

	relative := path.Join(datacenterFolders.VmFolder.InventoryPath, strings.TrimPrefix(folder, "/"))
	if found, relErr := session.Finder.Folder(ctx, relative); relErr == nil {
		return found, nil
	}

	return nil, err
}

func createClonedVM(ctx context.Context, log *zap.SugaredLogger, vmName string, config *Config, session *Session, containerLinuxUserdata string) (*object.VirtualMachine, error) {
	tpl, err := session.Finder.VirtualMachine(ctx, config.TemplateVMName)
	if err != nil {
		return nil, fmt.Errorf("failed to get template vm: %w", err)
	}

	// The target folder must already exist.
	targetVMFolder, err := resolveFolder(ctx, session, config.Folder)
	if err != nil {
		return nil, fmt.Errorf("failed to get target folder: %w", err)
	}

	relocateSpec := types.VirtualMachineRelocateSpec{
		DiskMoveType: string(types.VirtualMachineRelocateDiskMoveOptionsMoveAllDiskBackingsAndConsolidate),
		Folder:       types.NewReference(targetVMFolder.Reference()),
		Disk:         []types.VirtualMachineRelocateSpecDiskLocator{},
	}
	cloneSpec := types.VirtualMachineCloneSpec{
		PowerOn:  false,
		Template: false,
		Location: relocateSpec,
	}
	datastoreref, err := resolveDatastoreRef(ctx, log, config, session, tpl, targetVMFolder, &cloneSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve datastore: %w", err)
	}

	resourcepoolref, err := resolveResourcePoolRef(ctx, config, session)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve resourcePool: %w", err)
	}

	cloneSpec.Location.Datastore = datastoreref
	cloneSpec.Location.Pool = resourcepoolref
	// Create a cloned VM from the template VM's snapshot.
	// We split the cloning from the reconfiguring as those actions differ on the permission side.
	// It's nicer to tell which specific action failed due to lacking permissions.
	clonedVMTask, err := tpl.Clone(ctx, targetVMFolder, vmName, cloneSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to clone template vm: %w", err)
	}

	if err := clonedVMTask.WaitEx(ctx); err != nil {
		return nil, fmt.Errorf("error when waiting for result of clone task: %w", err)
	}
	virtualMachine, err := session.Finder.VirtualMachine(ctx, vmName)
	if err != nil {
		return nil, fmt.Errorf("failed to get virtual machine object after cloning: %w", err)
	}
	vmDevices, err := virtualMachine.Device(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list devices of template VM: %w", err)
	}

	var vAppAconfig *types.VmConfigSpec
	if containerLinuxUserdata != "" {
		userdataBase64 := base64.StdEncoding.EncodeToString([]byte(containerLinuxUserdata))

		// The properties describing userdata will already exist in the Flatcar VM template.
		// In order to overwrite them, we need to specify their numeric Key values,
		// which we'll extract from that template.
		var mvm mo.VirtualMachine
		if err := virtualMachine.Properties(ctx, virtualMachine.Reference(), []string{"config", "config.vAppConfig", "config.vAppConfig.property"}, &mvm); err != nil {
			return nil, fmt.Errorf("failed to extract vapp properties for flatcar: %w", err)
		}

		var propertySpecs []types.VAppPropertySpec
		if mvm.Config.VAppConfig.GetVmConfigInfo() == nil {
			return nil, fmt.Errorf("no vm config found in template '%s'. Make sure you import the correct OVA with the appropriate flatcar settings", config.TemplateVMName)
		}

		var (
			guestInfoUserData         string
			guestInfoUserDataEncoding string
		)

		guestInfoUserData = "guestinfo.ignition.config.data"
		guestInfoUserDataEncoding = "guestinfo.ignition.config.data.encoding"
		for _, item := range mvm.Config.VAppConfig.GetVmConfigInfo().Property {
			switch item.Id {
			case guestInfoUserData:
				propertySpecs = append(propertySpecs, types.VAppPropertySpec{
					ArrayUpdateSpec: types.ArrayUpdateSpec{
						Operation: types.ArrayUpdateOperationEdit,
					},
					Info: &types.VAppPropertyInfo{
						Key:   item.Key,
						Id:    item.Id,
						Value: userdataBase64,
					},
				})
			case guestInfoUserDataEncoding:
				propertySpecs = append(propertySpecs, types.VAppPropertySpec{
					ArrayUpdateSpec: types.ArrayUpdateSpec{
						Operation: types.ArrayUpdateOperationEdit,
					},
					Info: &types.VAppPropertyInfo{
						Key:   item.Key,
						Id:    item.Id,
						Value: "base64",
					},
				})
			}
		}

		vAppAconfig = &types.VmConfigSpec{Property: propertySpecs}
	}

	diskUUIDEnabled := true
	var deviceSpecs []types.BaseVirtualDeviceConfigSpec
	if config.DiskSizeGB != nil {
		disks, err := getDisksFromVM(ctx, virtualMachine)
		if err != nil {
			return nil, fmt.Errorf("failed to get disks from VM: %w", err)
		}
		// If this is wrong, the resulting error is `Invalid operation for device '0`
		// so verify again this is legit
		if err := validateDiskResizing(disks, *config.DiskSizeGB); err != nil {
			return nil, err
		}

		log.Debugw("Increasing disk size", "targetgb", *config.DiskSizeGB)
		disk := disks[0]
		disk.CapacityInBytes = *config.DiskSizeGB * gigaByte
		diskspec := &types.VirtualDeviceConfigSpec{Operation: types.VirtualDeviceConfigSpecOperationEdit, Device: disk}
		deviceSpecs = append(deviceSpecs, diskspec)
	}

	if config.VMNetName != "" || len(config.Networks) > 0 {
		networkSpecs, err := GetNetworkSpecs(ctx, session, vmDevices, config.VMNetName, config.Networks)
		if err != nil {
			return nil, fmt.Errorf("failed to get network specifications: %w", err)
		}
		deviceSpecs = append(deviceSpecs, networkSpecs...)
	}

	vmConfig := types.VirtualMachineConfigSpec{
		DeviceChange: deviceSpecs,
		Flags: &types.VirtualMachineFlagInfo{
			DiskUuidEnabled: &diskUUIDEnabled,
		},
		NumCPUs:    config.CPUs,
		MemoryMB:   config.MemoryMB,
		VAppConfig: vAppAconfig,
	}
	reconfigureTask, err := virtualMachine.Reconfigure(ctx, vmConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to reconfigure the VM: %w", err)
	}
	if err := reconfigureTask.WaitEx(ctx); err != nil {
		return nil, fmt.Errorf("error when waiting for result of the reconfigure task: %w", err)
	}

	// Ubuntu won't boot with attached floppy device, because it tries to write to it
	// which fails, because the floppy device does not contain a floppy disk
	// Upstream issue: https://bugs.launchpad.net/cloud-images/+bug/1573095
	if err := removeFloppyDevice(ctx, virtualMachine); err != nil {
		return nil, fmt.Errorf("failed to remove floppy device: %w", err)
	}
	return virtualMachine, nil
}

func resolveDatastoreRef(ctx context.Context, log *zap.SugaredLogger, config *Config, session *Session, vm *object.VirtualMachine, folder *object.Folder, cloneSpec *types.VirtualMachineCloneSpec) (*types.ManagedObjectReference, error) {
	// Based on https://github.com/vmware/govmomi/blob/v0.22.1/govc/vm/clone.go#L358
	if config.DatastoreCluster != "" && config.Datastore == "" {
		vmLog := log.With("vm", vm.Name(), "datastorecluster", config.DatastoreCluster)
		vmLog.Infow("Choosing initial datastore placement for vm from datastore cluster")

		storagePod, err := session.Finder.DatastoreCluster(ctx, config.DatastoreCluster)
		if err != nil {
			return nil, fmt.Errorf("failed to get datastore cluster: %w", err)
		}

		// Build pod selection spec from config spec
		podSelectionSpec := types.StorageDrsPodSelectionSpec{
			StoragePod: types.NewReference(storagePod.Reference()),
		}

		// Get the virtual machine reference
		vmref := vm.Reference()

		// TODO(irozzo) moveAllDiskBackingsAndConsolidate does not seem to work with RecommendDatastore,
		// try to better understand the reason and the implications.
		// https://code.vmware.com/docs/4206/vsphere-web-services-api-reference/doc/vim.vm.RelocateSpec.DiskMoveOptions.html
		cloneSpec.Location.DiskMoveType = string(types.VirtualMachineRelocateDiskMoveOptionsMoveAllDiskBackingsAndDisallowSharing)
		// Build the placement spec
		storagePlacementSpec := types.StoragePlacementSpec{
			Folder:           types.NewReference(folder.Reference()),
			Vm:               &vmref,
			CloneName:        vm.Name(),
			CloneSpec:        cloneSpec,
			PodSelectionSpec: podSelectionSpec,
			Type:             string(types.StoragePlacementSpecPlacementTypeClone),
		}

		// Get the storage placement result
		storageResourceManager := object.NewStorageResourceManager(session.Client.Client)
		result, err := storageResourceManager.RecommendDatastores(ctx, storagePlacementSpec)
		if err != nil {
			return nil, fmt.Errorf("error occurred while getting storage placement recommendation: %w", err)
		}

		// Get the recommendations
		recommendations := result.Recommendations
		if len(recommendations) == 0 {
			return nil, fmt.Errorf("no recommendations")
		}

		// Get the first recommendation
		ds := recommendations[0].Action[0].(*types.StoragePlacementAction).Destination.Reference()
		vmLog.Infow("Selected datastore from datastore cluster", "datastore", ds)

		return &ds, nil
	} else if config.DatastoreCluster == "" && config.Datastore != "" {
		datastore, err := session.Finder.Datastore(ctx, config.Datastore)
		if err != nil {
			return nil, fmt.Errorf("failed to get datastore: %w", err)
		}
		return types.NewReference(datastore.Reference()), nil
	}
	return nil, fmt.Errorf("please provide either a datastore or a datastore cluster")
}

func uploadAndAttachISO(ctx context.Context, log *zap.SugaredLogger, session *Session, vmRef *object.VirtualMachine, localIsoFilePath string) error {
	p := soap.DefaultUpload
	remoteIsoFilePath := fmt.Sprintf("%s/%s", vmRef.Name(), "cloud-init.iso")
	// Get the datastore where VM files are located
	datastore, err := getDatastoreFromVM(ctx, session, vmRef)
	if err != nil {
		return fmt.Errorf("error getting datastore from VM %s: %w", vmRef.Name(), err)
	}
	uploadLog := log.With("datastore", datastore, "source", localIsoFilePath, "destination", remoteIsoFilePath)
	uploadLog.Debug("Uploading userdata ISO to datastore")
	if err := datastore.UploadFile(ctx, localIsoFilePath, remoteIsoFilePath, &p); err != nil {
		return fmt.Errorf("failed to upload iso: %w", err)
	}
	uploadLog.Debug("Uploaded ISO file")

	// Find the cd-rom device and insert the cloud init iso file into it.
	devices, err := vmRef.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to get devices: %w", err)
	}

	// passing empty cd-rom name so that the first one gets returned
	cdrom, err := devices.FindCdrom("")
	if err != nil {
		return fmt.Errorf("failed to find cdrom device: %w", err)
	}
	cdrom.Connectable.StartConnected = true
	iso := datastore.Path(remoteIsoFilePath)
	return vmRef.EditDevice(ctx, devices.InsertIso(cdrom, iso))
}

// generateLocalUserdataISO writes a cloud-init NoCloud seed ISO (volume label
// "cidata", with user-data and meta-data in its root) to a new temporary
// directory. The returned cleanup function removes that directory and must be
// called once the ISO is no longer needed.
func generateLocalUserdataISO(userdata, name, localTempDir string) (isoFilePath string, cleanup func(), err error) {
	metadataTmpl, err := template.New("metadata").Parse(metaDataTemplate)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse metadata template: %w", err)
	}
	metadata := &bytes.Buffer{}
	templateContext := struct {
		InstanceID string
		Hostname   string
	}{
		InstanceID: name,
		Hostname:   name,
	}
	if err := metadataTmpl.Execute(metadata, templateContext); err != nil {
		return "", nil, fmt.Errorf("failed to render metadata: %w", err)
	}

	tmpDir, err := os.MkdirTemp(localTempDir, name+"-userdata-")
	if err != nil {
		return "", nil, fmt.Errorf("failed to create local temp directory for userdata iso: %w", err)
	}
	cleanup = func() {
		if err := os.RemoveAll(tmpDir); err != nil {
			utilruntime.HandleError(fmt.Errorf("failed to clean up local userdata iso directory %s: %w", tmpDir, err))
		}
	}
	defer func() {
		if err != nil {
			cleanup()
		}
	}()

	// go-diskfs stages the filesystem content in workDir and only writes the
	// actual image on Finalize().
	workDir := filepath.Join(tmpDir, "staging")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return "", nil, fmt.Errorf("failed to create iso staging directory: %w", err)
	}
	isoFilePath = filepath.Join(tmpDir, name+".iso")

	if err := writeCloudInitISO(isoFilePath, workDir, []byte(userdata), metadata.Bytes()); err != nil {
		return "", nil, err
	}

	return isoFilePath, cleanup, nil
}

// writeCloudInitISO creates an ISO9660 image at isoFilePath with Rock Ridge and
// Joliet extensions, labeled "cidata", containing user-data and meta-data.
// isoFilePath must not exist yet.
func writeCloudInitISO(isoFilePath, workDir string, userdata, metadata []byte) error {
	// The backing file keeps the size given here, so size it to the payload
	// plus headroom for the system area, volume descriptors, path tables and
	// directory records (Rock Ridge + Joliet), rounded up to whole blocks.
	size := int64(len(userdata)+len(metadata)) + isoHeadroomBytes
	size = (size + isoBlockSize - 1) / isoBlockSize * isoBlockSize

	d, err := diskfs.Create(isoFilePath, size, diskfs.SectorSizeDefault)
	if err != nil {
		return fmt.Errorf("failed to create userdata iso file %s: %w", isoFilePath, err)
	}
	defer d.Close()

	d.LogicalBlocksize = isoBlockSize
	fs, err := d.CreateFilesystem(disk.FilesystemSpec{
		Partition:   0,
		FSType:      filesystem.TypeISO9660,
		VolumeLabel: cloudInitVolumeLabel,
		WorkDir:     workDir,
	})
	if err != nil {
		return fmt.Errorf("failed to create iso9660 filesystem: %w", err)
	}

	for path, content := range map[string][]byte{
		"/user-data": userdata,
		"/meta-data": metadata,
	} {
		if err := writeFSFile(fs, path, content); err != nil {
			return err
		}
	}

	iso, ok := fs.(*iso9660.FileSystem)
	if !ok {
		return fmt.Errorf("unexpected filesystem type %T, expected iso9660", fs)
	}
	if err := iso.Finalize(iso9660.FinalizeOptions{
		RockRidge:        true,
		Joliet:           true,
		VolumeIdentifier: cloudInitVolumeLabel,
	}); err != nil {
		return fmt.Errorf("failed to finalize userdata iso: %w", err)
	}

	return nil
}

func writeFSFile(fs filesystem.FileSystem, path string, content []byte) error {
	f, err := fs.OpenFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return fmt.Errorf("failed to create %s in userdata iso: %w", path, err)
	}
	if _, err := f.Write(content); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to write %s in userdata iso: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close %s in userdata iso: %w", path, err)
	}
	return nil
}

func removeFloppyDevice(ctx context.Context, virtualMachine *object.VirtualMachine) error {
	vmDevices, err := virtualMachine.Device(ctx)
	if err != nil {
		return fmt.Errorf("failed to get device list: %w", err)
	}

	// If there is more than one floppy device attached, you will simply get the first one. We
	// assume this won't happen.
	floppyDevice, err := vmDevices.FindFloppy("")
	if err != nil {
		if err.Error() == "no floppy device found" {
			return nil
		}
		return fmt.Errorf("failed to find floppy: %w", err)
	}

	if err := virtualMachine.RemoveDevice(ctx, false, floppyDevice); err != nil {
		return fmt.Errorf("failed to remove floppy device: %w", err)
	}

	return nil
}

func getDisksFromVM(ctx context.Context, vm *object.VirtualMachine) ([]*types.VirtualDisk, error) {
	var props mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), nil, &props); err != nil {
		return nil, fmt.Errorf("error getting VM template reference: %w", err)
	}
	l := object.VirtualDeviceList(props.Config.Hardware.Device)
	disks := l.SelectByType((*types.VirtualDisk)(nil))

	var result []*types.VirtualDisk
	for _, disk := range disks {
		if assertedDisk := disk.(*types.VirtualDisk); assertedDisk != nil {
			result = append(result, assertedDisk)
		}
	}
	return result, nil
}

func validateDiskResizing(disks []*types.VirtualDisk, requestedSize int64) error {
	if diskLen := len(disks); diskLen != 1 {
		return fmt.Errorf("expected vm to have exactly one disk, got %d", diskLen)
	}
	requestedCapacityInBytes := requestedSize * gigaByte
	if requestedCapacityInBytes < disks[0].CapacityInBytes {
		attachedDiskSizeInGiB := disks[0].CapacityInBytes / gigaByte
		return fmt.Errorf("requested diskSizeGB %d is smaller than size of attached disk(%dGiB)", requestedSize, attachedDiskSizeInGiB)
	}
	return nil
}

// getDatastoreFromVM gets the datastore where the VM files are located.
func getDatastoreFromVM(ctx context.Context, session *Session, vmRef *object.VirtualMachine) (*object.Datastore, error) {
	var props mo.VirtualMachine
	// Obtain VM properties
	if err := vmRef.Properties(ctx, vmRef.Reference(), nil, &props); err != nil {
		return nil, fmt.Errorf("failed to get VM properties: %w", err)
	}
	datastorePathObj := new(object.DatastorePath)
	isSuccess := datastorePathObj.FromString(props.Summary.Config.VmPathName)
	if !isSuccess {
		return nil, fmt.Errorf("failed to parse volPath: %s", props.Summary.Config.VmPathName)
	}
	return session.Finder.Datastore(ctx, datastorePathObj.Datastore)
}

func resolveResourcePoolRef(ctx context.Context, config *Config, session *Session) (*types.ManagedObjectReference, error) {
	if config.ResourcePool != "" {
		targetResourcePool, err := session.Finder.ResourcePool(ctx, config.ResourcePool)
		if err != nil {
			return nil, fmt.Errorf("failed to get target resourcepool: %w", err)
		}
		return types.NewReference(targetResourcePool.Reference()), nil
	}
	return nil, nil
}

func attachTags(ctx context.Context, log *zap.SugaredLogger, config *Config, vm *object.VirtualMachine) error {
	restAPISession, err := NewRESTSession(ctx, config)
	if err != nil {
		return fmt.Errorf("failed to create REST API session: %w", err)
	}
	defer restAPISession.Logout(ctx)
	tagManager := tags.NewManager(restAPISession.Client)
	log.Debug("Attaching tags")
	for _, tag := range config.Tags {
		tagID, err := determineTagID(ctx, tagManager, tag)
		if err != nil {
			return err
		}

		if err := tagManager.AttachTag(ctx, tagID, vm.Reference()); err != nil {
			log.Debugw("Failed to attach tag; it was successfully deleted", "tag", tag)
			return fmt.Errorf("failed to attach tag to VM: %v %w", tag.Name, err)
		}
	}
	return nil
}

func detachTags(ctx context.Context, log *zap.SugaredLogger, config *Config, vm *object.VirtualMachine) error {
	restAPISession, err := NewRESTSession(ctx, config)
	if err != nil {
		return fmt.Errorf("failed to create REST API session: %w", err)
	}
	defer restAPISession.Logout(ctx)
	tagManager := tags.NewManager(restAPISession.Client)

	attachedTags, err := tagManager.GetAttachedTags(ctx, vm.Reference())
	if err != nil {
		return fmt.Errorf("failed to get attached tags for the VM: %s, %w", vm.Name(), err)
	}
	log.Debug("Deleting tags")
	for _, tag := range attachedTags {
		tagID, err := determineTagID(ctx, tagManager, tag)
		if err != nil {
			return err
		}

		err = tagManager.DetachTag(ctx, tagID, vm.Reference())
		if err != nil {
			return fmt.Errorf("failed to delete tag: %v %w", tag, err)
		}
	}

	return nil
}

func determineTagID(ctx context.Context, tagManager *tags.Manager, tag tags.Tag) (string, error) {
	if tag.ID != "" {
		return tag.ID, nil
	}

	apiTag, err := tagManager.GetTagForCategory(ctx, tag.Name, tag.CategoryID)
	if err != nil {
		return "", fmt.Errorf("failed to retrieve tag: %v %w", tag.Name, err)
	}
	return apiTag.ID, nil
}

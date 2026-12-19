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
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/google/go-cmp/cmp"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/zap"
)

func TestResolveDatastoreRef(t *testing.T) {
	tests := []struct {
		name    string
		config  *Config
		wantErr bool
	}{
		{
			name: "Only Datastore defined",
			config: &Config{
				Datastore: "LocalDS_0",
			},
			wantErr: false,
		},
		{
			name: "Only DatastoreCluster defined",
			config: &Config{
				DatastoreCluster: "DC0_POD0",
			},
			wantErr: false,
		},
		{
			name: "Unknown DatastoreCluster",
			config: &Config{
				DatastoreCluster: "DC0_POD1",
			},
			wantErr: true,
		},
		{
			name: "Both Datastore and DatastoreCluster defined",
			config: &Config{
				Datastore:        "LocalDS_0",
				DatastoreCluster: "DC0_POD0",
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			model := simulator.VPX()
			// Pod == StoragePod == StorageCluster
			model.Pod++
			model.Cluster++

			defer model.Remove()
			err := model.Create()
			if err != nil {
				log.Fatal(err)
			}

			// Override the default StorageResourceManager for the purpose of the unit test.
			ds := simulator.Map.Any("Datastore").(*simulator.Datastore)
			obj := simulator.Map.Get(model.ServiceContent.StorageResourceManager.Reference()).(*simulator.StorageResourceManager)
			csrm := &CustomStorageResourceManager{obj, ds}
			simulator.Map.Put(csrm)

			s := model.Service.NewServer()
			defer s.Close()

			// Setup config to be able to login to the simulator
			// Remove trailing `/sdk` as it is appended by the session constructor
			tt.config.VSphereURL = strings.TrimSuffix(s.URL.String(), "/sdk")
			tt.config.Username = simulator.DefaultLogin.Username()
			tt.config.Password, _ = simulator.DefaultLogin.Password()
			tt.config.Datacenter = "DC0"

			session, err := NewSession(ctx, tt.config)
			defer session.Logout(ctx)
			if err != nil {
				t.Fatalf("error creating session: %v", err)
			}
			dc, err := session.Datacenter.Folders(ctx)
			if err != nil {
				t.Fatalf("error getting datacenter folders: %v", err)
			}
			vmFolder := dc.VmFolder
			vms, err := session.Finder.VirtualMachineList(ctx, "*")
			if err != nil {
				t.Fatalf("error getting virtual machines: %v", err)
			}

			got, err := resolveDatastoreRef(ctx, zap.NewNop().Sugar(), tt.config, session, vms[2], vmFolder, &types.VirtualMachineCloneSpec{})
			if (err != nil) != tt.wantErr {
				t.Errorf("resolveDatastoreRef() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err == nil && got == nil {
				t.Errorf("resolveDatastoreRef() should be not empty")
			}
		})
	}
}

type CustomStorageResourceManager struct {
	*simulator.StorageResourceManager
	ds *simulator.Datastore
}

// RecommendDatastores always return a recommendation for the purposes of the test.
func (c *CustomStorageResourceManager) RecommendDatastores(_ *types.RecommendDatastores) soap.HasFault {
	body := &methods.RecommendDatastoresBody{}
	res := &types.RecommendDatastoresResponse{}
	ds := c.ds.Reference()
	res.Returnval.Recommendations = append(res.Returnval.Recommendations, types.ClusterRecommendation{
		Key:            "0",
		Type:           "V1",
		Time:           time.Now(),
		Reason:         "storagePlacement",
		ReasonText:     "Satisfy storage initial placement requests",
		WarningDetails: (*types.LocalizableMessage)(nil),
		Prerequisite:   nil,
		Action: []types.BaseClusterAction{
			&types.StoragePlacementAction{
				ClusterAction: types.ClusterAction{
					Type:   "StoragePlacementV1",
					Target: (*types.ManagedObjectReference)(nil),
				},
				Vm:          (*types.ManagedObjectReference)(nil),
				Destination: ds,
			},
		},
	},
	)

	body.Res = res
	return body
}

func TestResolveResourcePoolRef(t *testing.T) {
	tests := []struct {
		name                 string
		config               *Config
		wantErr              bool
		wantResourcePool     bool
		expectedResourcePool string
	}{
		{
			name:             "No Resource Pool specified",
			config:           &Config{},
			wantErr:          false,
			wantResourcePool: false,
		},
		{
			name: "Resource Pool specified",
			config: &Config{
				ResourcePool: "DC0_C0_RP1",
			},
			wantErr:              false,
			wantResourcePool:     true,
			expectedResourcePool: "DC0_C0_RP1",
		},
		{
			name: "Resource Pool specified missing",
			config: &Config{
				ResourcePool: "DC0_C0_RP1_WRONG",
			},
			wantErr:          true,
			wantResourcePool: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			model := simulator.VPX()
			model.Pool++
			model.Cluster++

			defer model.Remove()
			err := model.Create()
			if err != nil {
				log.Fatal(err)
			}

			s := model.Service.NewServer()
			defer s.Close()

			// Setup config to be able to login to the simulator
			// Remove trailing `/sdk` as it is appended by the session constructor
			tt.config.VSphereURL = strings.TrimSuffix(s.URL.String(), "/sdk")
			tt.config.Username = simulator.DefaultLogin.Username()
			tt.config.Password, _ = simulator.DefaultLogin.Password()
			tt.config.Datacenter = "DC0"

			session, err := NewSession(ctx, tt.config)
			defer session.Logout(ctx)
			if err != nil {
				t.Fatalf("error creating session: %v", err)
			}

			got, err := resolveResourcePoolRef(ctx, tt.config, session)
			if (err != nil) != tt.wantErr {
				t.Errorf("error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantResourcePool != (got != nil) {
				t.Errorf("resourcePool = %v, wantResourcePool %v", got, tt.wantResourcePool)
			}
			if tt.wantResourcePool {
				rp := object.NewResourcePool(session.Client.Client, got.Reference())
				n, _ := rp.ObjectName(ctx)
				if e, a := tt.expectedResourcePool, n; e != a {
					t.Errorf("expected resource pool %v but got %+v", e, a)
				}
			}
		})
	}
}

func TestGenerateLocalUserdataISO(t *testing.T) {
	tests := []struct {
		name     string
		userdata string
	}{
		{
			name:     "regular userdata",
			userdata: "#cloud-config\nhostname: node-1\nruncmd:\n  - echo hello\n",
		},
		{
			name:     "empty userdata",
			userdata: "",
		},
		{
			name:     "large userdata",
			userdata: "#cloud-config\n" + strings.Repeat("# padding line for a large userdata payload\n", 200_000),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const machineName = "machine-abc"
			isoPath, cleanup, err := generateLocalUserdataISO(test.userdata, machineName, t.TempDir())
			if err != nil {
				t.Fatalf("generateLocalUserdataISO() error = %v", err)
			}

			info, err := os.Stat(isoPath)
			if err != nil {
				t.Fatalf("failed to stat iso: %v", err)
			}
			if info.Size()%isoBlockSize != 0 {
				t.Errorf("iso size %d is not a multiple of %d", info.Size(), isoBlockSize)
			}

			d, err := diskfs.Open(isoPath, diskfs.WithOpenMode(diskfs.ReadOnly))
			if err != nil {
				t.Fatalf("failed to open iso: %v", err)
			}
			defer d.Close()

			fs, err := d.GetFilesystem(0)
			if err != nil {
				t.Fatalf("failed to read iso filesystem: %v", err)
			}
			if fs.Type() != filesystem.TypeISO9660 {
				t.Fatalf("filesystem type = %v, want iso9660", fs.Type())
			}
			// go-diskfs pads the volume identifier with NULs rather than spaces;
			// blkid (used by cloud-init to find the seed) trims either.
			if got := strings.TrimRight(fs.Label(), "\x00 "); got != cloudInitVolumeLabel {
				t.Errorf("volume label = %q, want %q", got, cloudInitVolumeLabel)
			}

			if got := readISOFile(t, fs, "/user-data"); got != test.userdata {
				t.Errorf("user-data mismatch: got %d bytes, want %d bytes", len(got), len(test.userdata))
			}
			wantMetadata := "instance-id: " + machineName + "\nlocal-hostname: " + machineName
			if got := readISOFile(t, fs, "/meta-data"); got != wantMetadata {
				t.Errorf("meta-data = %q, want %q", got, wantMetadata)
			}

			cleanup()
			if _, err := os.Stat(filepath.Dir(isoPath)); !os.IsNotExist(err) {
				t.Errorf("expected iso directory to be removed after cleanup, stat err = %v", err)
			}
		})
	}
}

func readISOFile(t *testing.T, fs filesystem.FileSystem, path string) string {
	t.Helper()

	f, err := fs.OpenFile(path, os.O_RDONLY)
	if err != nil {
		t.Fatalf("failed to open %s: %v", path, err)
	}
	defer f.Close()

	content, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("failed to read %s: %v", path, err)
	}
	return string(content)
}

// TestGenerateLocalUserdataISOMatchesGolden compares the ISO written by
// generateLocalUserdataISO with testdata/cidata-golden.iso, which was created
// by genisoimage (see testdata/generate-golden-iso.sh) from the same inputs.
// The images are not byte-identical (timestamps, layout and padding differ),
// so the comparison covers what cloud-init's NoCloud datasource relies on:
// volume label, Joliet/Rock Ridge extensions, root file names and contents.
func TestGenerateLocalUserdataISOMatchesGolden(t *testing.T) {
	const (
		goldenISO   = "testdata/cidata-golden.iso"
		machineName = "golden-machine"
	)

	userdata, err := os.ReadFile("testdata/cidata/user-data")
	if err != nil {
		t.Fatalf("failed to read userdata fixture: %v", err)
	}

	isoPath, cleanup, err := generateLocalUserdataISO(string(userdata), machineName, t.TempDir())
	if err != nil {
		t.Fatalf("generateLocalUserdataISO() error = %v", err)
	}
	defer cleanup()

	want := summarizeISO(t, goldenISO)
	got := summarizeISO(t, isoPath)

	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("generated ISO differs from golden ISO (-golden +generated):\n%s", diff)
	}
}

type isoSummary struct {
	Label  string
	Joliet bool
	// Files maps root directory entry names to their contents. Names are read
	// through Rock Ridge, so lowercase names with dashes prove it is present.
	Files map[string]string
}

func summarizeISO(t *testing.T, path string) isoSummary {
	t.Helper()

	d, err := diskfs.Open(path, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		t.Fatalf("failed to open %s: %v", path, err)
	}
	defer d.Close()

	fs, err := d.GetFilesystem(0)
	if err != nil {
		t.Fatalf("failed to read filesystem of %s: %v", path, err)
	}
	if fs.Type() != filesystem.TypeISO9660 {
		t.Fatalf("%s: filesystem type = %v, want iso9660", path, fs.Type())
	}

	// ReadDir takes io/fs-style paths, so the root is "." rather than "/".
	entries, err := fs.ReadDir(".")
	if err != nil {
		t.Fatalf("failed to list root of %s: %v", path, err)
	}
	files := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			t.Errorf("%s: unexpected directory %q in root", path, e.Name())
			continue
		}
		files[e.Name()] = readISOFile(t, fs, "/"+e.Name())
	}

	return isoSummary{
		// genisoimage pads the volume identifier with spaces, go-diskfs with
		// NULs; blkid (used by cloud-init) trims both.
		Label:  strings.TrimRight(fs.Label(), "\x00 "),
		Joliet: hasJolietSVD(t, path),
		Files:  files,
	}
}

// hasJolietSVD reports whether the ISO has a Joliet supplementary volume
// descriptor (type 2 with a UCS-2 escape sequence "%/@", "%/C" or "%/E").
func hasJolietSVD(t *testing.T, path string) bool {
	t.Helper()

	const (
		sectorSize  = 2048
		firstVDLBA  = 16
		vdTypeSVD   = 2
		vdTypeTerm  = 255
		escapeStart = 88
	)

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("failed to open %s: %v", path, err)
	}
	defer f.Close()

	buf := make([]byte, sectorSize)
	for lba := int64(firstVDLBA); ; lba++ {
		if _, err := f.ReadAt(buf, lba*sectorSize); err != nil {
			t.Fatalf("failed to read volume descriptor %d of %s: %v", lba, path, err)
		}
		if string(buf[1:6]) != "CD001" {
			t.Fatalf("%s: invalid volume descriptor at sector %d", path, lba)
		}
		switch buf[0] {
		case vdTypeTerm:
			return false
		case vdTypeSVD:
			switch string(buf[escapeStart : escapeStart+3]) {
			case "%/@", "%/C", "%/E":
				return true
			}
		}
	}
}

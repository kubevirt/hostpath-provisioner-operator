/*
Copyright 2021 The hostpath provisioner operator Authors.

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
package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	mount "github.com/moby/sys/mountinfo"
	ginkgo "github.com/onsi/ginkgo/v2"
	gomega "github.com/onsi/gomega"
	"golang.org/x/sys/unix"
)

// Remove all stacked layers, leave the parent mounted, and stop immediately on errors.
func TestUnmountTargetLayers(t *testing.T) {
	for _, tc := range []struct {
		name          string
		layers        int
		lookupErrorAt int
		emptyResult   bool
		multiple      bool
		failUnmount   bool
		want          bool
		wantUnmounts  int
	}{
		{name: "already unmounted", want: true},
		{name: "one layer", layers: 1, want: true, wantUnmounts: 1},
		{name: "five layers", layers: 5, want: true, wantUnmounts: 5},
		{name: "lookup failed", layers: 3, lookupErrorAt: 1},
		{name: "recheck failed", layers: 3, lookupErrorAt: 2, wantUnmounts: 1},
		{name: "unmount failed", layers: 3, failUnmount: true, wantUnmounts: 1},
		{name: "empty lookup", emptyResult: true},
		{name: "ambiguous lookup", multiple: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalFind, originalUnmount := findMntByVolume, unmountPathCommand
			t.Cleanup(func() { findMntByVolume, unmountPathCommand = originalFind, originalUnmount })
			const target = "/var/hpvolumes/csi/"
			remaining, lookups, unmounts := tc.layers, 0, 0
			findMntByVolume = func(path string) ([]byte, error) {
				if path != target {
					t.Fatalf("lookup path=%q, want %q", path, target)
				}
				lookups++
				if lookups == tc.lookupErrorAt {
					return nil, errors.New("lookup failed")
				}
				mountpoint := "/var/hpvolumes"
				if remaining > 0 {
					mountpoint = "/var/hpvolumes/csi"
				}
				mounts := []FindmntInfo{{Target: mountpoint}}
				if tc.emptyResult {
					mounts = nil
				}
				if tc.multiple {
					mounts = append(mounts, FindmntInfo{Target: mountpoint})
				}
				return json.Marshal(FileSystems{Filesystems: mounts})
			}
			unmountPathCommand = func(path string) ([]byte, error) {
				unmounts++
				if path != target || remaining == 0 {
					t.Fatalf("must only unmount target layers: path=%q remaining=%d", path, remaining)
				}
				if tc.failUnmount {
					return []byte("busy"), errors.New("unmount failed")
				}
				remaining--
				return nil, nil
			}
			if got := unmountTargetLayers(target); got != tc.want || unmounts != tc.wantUnmounts {
				t.Fatalf("result=%t unmounts=%d, want %t and %d", got, unmounts, tc.want, tc.wantUnmounts)
			}
			if tc.want && lookups != tc.layers+1 {
				t.Fatalf("lookups=%d, want %d including final confirmation", lookups, tc.layers+1)
			}
		})
	}
}

// Locate tune2fs through PATH, skipping files that cannot be executed.
func TestPrepareBlockDeviceFilesystemFindsTune2fs(t *testing.T) {
	firstDir, binDir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(firstDir, "tune2fs"), []byte("not executable"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "tune2fs"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$TUNE2FS_TEST_OUTPUT\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", firstDir+string(os.PathListSeparator)+binDir)
	outputPath := filepath.Join(t.TempDir(), "arguments")
	t.Setenv("TUNE2FS_TEST_OUTPUT", outputPath)
	originalType := fsTypeCommand
	t.Cleanup(func() { fsTypeCommand = originalType })
	fsTypeCommand = func(string) ([]byte, error) { return []byte("ext4"), nil }
	if err := prepareBlockDeviceFilesystem("/dev/pool with spaces"); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "-O\nproject,quota\n-Q\nprjquota\n/dev/pool with spaces\n" {
		t.Fatalf("unexpected tune2fs arguments: %q", out)
	}
}

// Format only blank devices. Existing XFS needs no preparation, while ext4 uses tune2fs.
func TestPrepareBlockDeviceFilesystem(t *testing.T) {
	binDir := t.TempDir()
	tune2fsPath := filepath.Join(binDir, "tune2fs")
	if err := os.WriteFile(tune2fsPath, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	for _, tc := range []struct {
		name       string
		fsType     string
		fail       bool
		wantFormat int
		wantTune   int
	}{
		{name: "blank device", wantFormat: 1},
		{name: "existing XFS", fsType: "xfs\n"},
		{name: "existing ext4", fsType: "ext4\n", wantTune: 1},
		{name: "format failure", fail: true, wantFormat: 1},
		{name: "ext4 preparation failure", fsType: "ext4", fail: true, wantTune: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalType, originalCreate, originalRun := fsTypeCommand, createXfs, runQuotaCommand
			t.Cleanup(func() { fsTypeCommand, createXfs, runQuotaCommand = originalType, originalCreate, originalRun })
			const device = "/dev/test-pool"
			failure := errors.New("preparation failed")
			formats, tunes := 0, 0
			fsTypeCommand = func(path string) ([]byte, error) {
				if path != device {
					t.Fatalf("device=%q, want %q", path, device)
				}
				return []byte(tc.fsType), nil
			}
			prepare := func(path string) ([]byte, error) {
				if path != device {
					t.Fatalf("device=%q, want %q", path, device)
				}
				if tc.fail {
					return nil, failure
				}
				return nil, nil
			}
			createXfs = func(path string) ([]byte, error) { formats++; return prepare(path) }
			runQuotaCommand = func(command string, args ...string) error {
				wantArgs := []string{"-O", "project,quota", "-Q", "prjquota", device}
				if command != tune2fsPath || !reflect.DeepEqual(args, wantArgs) {
					t.Fatalf("command=%s args=%q, want %s %q", command, args, tune2fsPath, wantArgs)
				}
				tunes++
				_, err := prepare(device)
				return err
			}
			err := prepareBlockDeviceFilesystem(device)
			if tc.fail && !errors.Is(err, failure) || !tc.fail && err != nil {
				t.Fatalf("error=%v, want failure=%t", err, tc.fail)
			}
			if formats != tc.wantFormat || tunes != tc.wantTune {
				t.Fatalf("format calls=%d tune2fs calls=%d, want %d and %d", formats, tunes, tc.wantFormat, tc.wantTune)
			}
		})
	}
}

// Mount the device itself, such as /dev/rbd0, without formatting it.
func TestFilesystemPoolMountsBackingDevice(t *testing.T) {
	for _, fsType := range []string{"ext4", "xfs"} {
		t.Run(fsType, func(t *testing.T) {
			const target = "/var/hpvolumes/csi"
			fake := newFilesystemQuotaFake(fsType)
			sourceMountInfo := fake.sourceMountInfo
			system := fake.ops()
			var mounts []*mount.Info
			system.readMounts = func(path string) ([]*mount.Info, error) {
				if path != "/host/proc/1/mountinfo" {
					t.Fatalf("remount must not inspect the container source: %s", path)
				}
				return mounts, nil
			}
			mountCalls, failMount := 0, false
			system.runHost = func(command string, args ...string) error {
				switch command {
				case "/usr/bin/mkdir":
					return nil
				case "/usr/bin/mount":
					mountCalls++
					want := []string{"-t", fsType, "-o", "rw,relatime,stripe=1024,prjquota", "/dev/rbd0", target}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("mount args=%v, want %v", args, want)
					}
					if failMount {
						return errors.New("mount failed")
					}
					mountedMountInfo := *sourceMountInfo
					mountedMountInfo.Mountpoint, mountedMountInfo.Options = target, "rw,prjquota"
					mounts = []*mount.Info{&mountedMountInfo}
					return nil
				default:
					t.Fatalf("unexpected preparation command during remount: %s %v", command, args)
					return nil
				}
			}
			for _, wantCalls := range []int{1, 1, 2} {
				if wantCalls == 2 {
					mounts = nil // The target was unmounted; use the device again.
				}
				if err := mountFilesystemTarget(sourceMountInfo, target, "/host", system); err != nil || mountCalls != wantCalls {
					t.Fatalf("mount calls=%d, want %d; error=%v", mountCalls, wantCalls, err)
				}
			}
			// Retry a failed mount using the same saved device information.
			mounts, failMount = nil, true
			if err := mountFilesystemTarget(sourceMountInfo, target, "/host", system); err == nil {
				t.Fatal("expected mount failure")
			}
			failMount = false
			if err := mountFilesystemTarget(sourceMountInfo, target, "/host", system); err != nil {
				t.Fatalf("retry mounting device failed: %v", err)
			}
		})
	}
}

// Recreate a missing staging mount from saved settings without looking at /source.
// Later checks should leave the restored staging mount alone.
func TestFilesystemStagingMountRecovery(t *testing.T) {
	for _, fsType := range []string{"ext4", "xfs", "nfs4"} {
		t.Run(fsType, func(t *testing.T) {
			fake := newFilesystemQuotaFake(fsType)
			stagingMountInfo := fake.hostMountInfo
			stagingMountInfo.Mountpoint = "/var/lib/kubelet/plugins/kubernetes.io/csi/driver/hash/globalmount/volume"
			if fsType == "nfs4" {
				stagingMountInfo.Source = "server:/export"
			}
			savedMountInfo, err := findCSIStagingMount([]*mount.Info{stagingMountInfo}, fake.sourceMountInfo)
			if err != nil || savedMountInfo == nil {
				t.Fatalf("save staging: mount=%+v error=%v", savedMountInfo, err)
			}
			system := fake.ops()
			var current []*mount.Info
			system.readMounts = func(path string) ([]*mount.Info, error) {
				if path != "/host/proc/1/mountinfo" {
					t.Fatalf("recovery must not read the missing /source mount: %s", path)
				}
				return current, nil
			}
			mountCalls, fail := 0, false
			system.runHost = func(command string, args ...string) error {
				if command == "/usr/bin/mkdir" {
					return nil
				}
				options := "rw,relatime,stripe=1024"
				if fsType != "nfs4" {
					options += ",prjquota"
				}
				want := []string{"-t", fsType, "-o", options, stagingMountInfo.Source, stagingMountInfo.Mountpoint}
				if command != "/usr/bin/mount" || !reflect.DeepEqual(args, want) {
					t.Fatalf("unexpected recovery command: %s %v; want mount %v", command, args, want)
				}
				mountCalls++
				if fail {
					return errors.New("staging mount failed")
				}
				mountedMountInfo := *savedMountInfo
				mountedMountInfo.Options, mountedMountInfo.VFSOptions = options, ""
				current = []*mount.Info{&mountedMountInfo}
				return nil
			}
			for _, wantCalls := range []int{1, 1, 2} {
				if wantCalls == 2 {
					current = nil
				}
				if err := mountFilesystemTarget(savedMountInfo, savedMountInfo.Mountpoint, "/host", system); err != nil || mountCalls != wantCalls {
					t.Fatalf("mount calls=%d, want %d; error=%v", mountCalls, wantCalls, err)
				}
			}
			// Keep the saved settings after failure so the next loop can retry.
			current, fail = nil, true
			if err := mountFilesystemTarget(savedMountInfo, savedMountInfo.Mountpoint, "/host", system); err == nil {
				t.Fatal("expected staging mount failure")
			}
			fail = false
			if err := mountFilesystemTarget(savedMountInfo, savedMountInfo.Mountpoint, "/host", system); err != nil {
				t.Fatalf("staging retry failed: %v", err)
			}
		})
	}
}

// Do not cover another mounted directory or use a device that differs from the source mount.
func TestFilesystemPoolRemountRefusesChangedIdentity(t *testing.T) {
	const target = "/var/hpvolumes/csi"
	for _, tc := range []struct {
		name        string
		wrongDevice bool
		mountRoot   string
		stacked     bool
		want        string
	}{
		{name: "device number changed", wrongDevice: true, want: "does not match"},
		{name: "different target directory", mountRoot: "/other", want: "different filesystem or directory"},
		{name: "stacked target", mountRoot: "/", stacked: true, want: "stacked mounts"},
		{name: "quotas disabled", mountRoot: "/", want: "without project quota"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFilesystemQuotaFake("xfs")
			fake.wrongDevice = tc.wrongDevice
			sourceMountInfo := fake.sourceMountInfo
			system := fake.ops()
			system.readMounts = func(string) ([]*mount.Info, error) {
				if tc.mountRoot == "" {
					return nil, nil
				}
				mountInfo := quotaTestMount(target, tc.mountRoot)
				mountInfo.FSType = "xfs"
				if tc.stacked {
					return []*mount.Info{mountInfo, mountInfo}, nil
				}
				return []*mount.Info{mountInfo}, nil
			}
			system.runHost = func(command string, args ...string) error {
				t.Fatalf("must refuse unsafe target/device before running %s %v", command, args)
				return nil
			}
			if err := mountFilesystemTarget(sourceMountInfo, target, "/host", system); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%v, want %q", err, tc.want)
			}
		})
	}
}

// Use a device or NFS export when possible.
// Keep a bind when the pool is only a directory on a local disk.
func TestFilesystemMountSource(t *testing.T) {
	for _, tc := range []struct {
		name, fsType, source, root, want string
		direct                           bool
	}{
		{"ext4 device", "ext4", "/dev/rbd0", "/", "/dev/rbd0", true},
		{"XFS device", "xfs", "/dev/rbd1", "/", "/dev/rbd1", true},
		{"RHCOS device", "xfs", rhcosPrefix + "/dev/rbd0", "/", "/dev/rbd0", true},
		{"local subdirectory", "xfs", "/dev/vda1", "/var/hpvolumes", "/dev/vda1", false},
		{"NFS export", "nfs", "server:/export", "/", "server:/export", true},
		{"NFS root export", "nfs4", "server:/", "/", "server:/", true},
		{"NFS subdirectory", "nfs4", "server:/export/", "/pool", "server:/export/pool", true},
		{"IPv6 NFS export", "nfs4", "[2001:db8::1]:/export", "/pool", "[2001:db8::1]:/export/pool", true},
		{"other network filesystem", "ceph", "server:/share", "/", "server:/share", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, direct := filesystemMountSource(&mount.Info{FSType: tc.fsType, Source: tc.source, Root: tc.root})
			if source != tc.want || direct != tc.direct {
				t.Fatalf("source=%q direct=%t, want %q and %t", source, direct, tc.want, tc.direct)
			}
		})
	}
}

// Mount NFS from its server/export and leave quota flags out.
// Other filesystems without quota support should keep their original options too.
func TestFilesystemMountWithoutProjectQuotas(t *testing.T) {
	for _, fsType := range []string{"nfs", "nfs4", "ext3"} {
		t.Run(fsType, func(t *testing.T) {
			const target = "/var/hpvolumes/csi"
			fake := newFilesystemQuotaFake(fsType)
			sourceMountInfo := fake.sourceMountInfo
			sourceMountInfo.Options, sourceMountInfo.VFSOptions = "rw,relatime", "rw"
			network := fsType != "ext3"
			wantSource := "/dev/rbd0"
			if network {
				sourceMountInfo.Source, sourceMountInfo.Root = "server:/export", "/pool"
				wantSource = "server:/export/pool"
			}
			system := fake.ops()
			var mounts []*mount.Info
			system.readMounts = func(string) ([]*mount.Info, error) { return mounts, nil }
			if network {
				system.stat = func(string, *unix.Stat_t) error {
					t.Fatal("NFS must not inspect a local block device")
					return nil
				}
			}
			mountCalls := 0
			system.runHost = func(command string, args ...string) error {
				if command == "/usr/bin/mkdir" {
					return nil
				}
				want := []string{"-t", fsType, "-o", "rw,relatime", wantSource, target}
				if command != "/usr/bin/mount" || !reflect.DeepEqual(args, want) {
					t.Fatalf("command=%s args=%v, want mount %v without bind or quota flags", command, args, want)
				}
				mountCalls++
				mountedMountInfo := *sourceMountInfo
				mountedMountInfo.Mountpoint = target
				if network {
					mountedMountInfo.Source, mountedMountInfo.Root, mountedMountInfo.Minor = wantSource, "/", sourceMountInfo.Minor+1
				}
				mounts = []*mount.Info{&mountedMountInfo}
				return nil
			}
			for _, wantCalls := range []int{1, 1, 2} {
				if wantCalls == 2 {
					mounts = nil
				}
				if err := mountFilesystemTarget(sourceMountInfo, target, "/host", system); err != nil || mountCalls != wantCalls {
					t.Fatalf("mount calls=%d, want %d; error=%v", mountCalls, wantCalls, err)
				}
			}
			if network {
				mounts[0].Source = "server:/another-pool"
				if err := mountFilesystemTarget(sourceMountInfo, target, "/host", system); err == nil {
					t.Fatal("must refuse an existing target from a different NFS export")
				}
			}
		})
	}
}

var _ = ginkgo.Describe("Mounter tests", func() {
	ginkgo.Context("filterGlobalMounts", func() {
		ginkgo.It("should filter to global mount when multiple mounts exist", func() {
			infos := []FindmntInfo{
				{
					Target: "/var/lib/kubelet/plugins/kubernetes.io/csi/openshift-storage.cephfs.csi.ceph.com/abc123/globalmount",
					Source: "csi-cephfs-node@cluster.cephfs=/volumes/csi/csi-vol-123/abc",
				},
				{
					Target: "/var/lib/kubelet/pods/pod-uid-123/volumes/kubernetes.io~csi/pvc-abc/mount",
					Source: "csi-cephfs-node@cluster.cephfs=/volumes/csi/csi-vol-123/abc",
				},
			}
			result := filterGlobalMounts(infos)
			gomega.Expect(result).To(gomega.HaveLen(1))
			gomega.Expect(result[0].Target).To(gomega.ContainSubstring("/globalmount"))
		})

		ginkgo.It("should return empty when no global mount is found", func() {
			infos := []FindmntInfo{
				{
					Target: "/var/lib/kubelet/pods/pod-uid-1/volumes/kubernetes.io~csi/pvc-1/mount",
					Source: "some-source",
				},
				{
					Target: "/var/lib/kubelet/pods/pod-uid-2/volumes/kubernetes.io~csi/pvc-2/mount",
					Source: "some-source",
				},
			}
			result := filterGlobalMounts(infos)
			gomega.Expect(result).To(gomega.BeEmpty())
		})

		ginkgo.It("should return single global mount unchanged", func() {
			infos := []FindmntInfo{
				{
					Target: "/var/lib/kubelet/plugins/kubernetes.io/csi/driver/abc123/globalmount",
					Source: "nfs-server:/share",
				},
			}
			result := filterGlobalMounts(infos)
			gomega.Expect(result).To(gomega.HaveLen(1))
		})
	})

	ginkgo.Context("lsblk JSON parsing", func() {
		intJSON := `{
			"blockdevices": [
			   {"name": "vdb", "maj:min": "252:16", "rm": "1", "size": "120G", "ro": "0", "type": "disk", "mountpoint": "/host/var/hpvolumes/csi"}
			]
		 }`
		boolJSON := `{
			"blockdevices": [
			   {"name":"rbd0", "maj:min":"251:0", "rm":true, "size":"120G", "ro":false, "type":"disk", "mountpoint":"/host/var/hpvolumes/csi"}
			]
		 }`

		ginkgo.DescribeTable("should not panic over json booleans with", func(jsonStr string) {
			// Override lsblk cmd
			lsblkCommand = func(source string) ([]byte, error) {
				gomega.Expect(source).To(gomega.Equal("test"))
				return []byte(jsonStr), nil
			}

			deviceInfos, err := lookupDeviceInfoByVolume("test")
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			gomega.Expect(deviceInfos[0].Size).To(gomega.Equal("120G"))
		},
			ginkgo.Entry("integer value", intJSON),
			ginkgo.Entry("actual boolean", boolJSON),
		)
	})

	ginkgo.Context("selectBindSource", func() {
		const (
			pool     = "/var/lib/kubelet/pods/mounter/volumes/kubernetes.io~csi/pool/mount"
			consumer = "/var/lib/kubelet/pods/consumer/volumes/kubernetes.io~csi/pvc/mount"
			target   = "/var/hpvolumes/csi"
		)

		// Every entry models an NFS mount with the pool's device number and
		// Root="/", so only directory identity distinguishes the pool.
		ginkgo.DescribeTable("should select the source directory", func(mountpoints []string, targetSource, stale, want string, wantErr bool) {
			poolInfo, err := os.Stat(ginkgo.GinkgoT().TempDir())
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			consumerInfo, err := os.Stat(ginkgo.GinkgoT().TempDir())
			gomega.Expect(err).ToNot(gomega.HaveOccurred())
			files := map[string]os.FileInfo{pool: poolInfo, consumer: consumerInfo}
			files[target] = files[targetSource]
			stat := func(path string) (os.FileInfo, error) {
				if info := files[path]; info != nil && path != stale {
					return info, nil
				}
				return nil, &os.PathError{Op: "stat", Path: path, Err: syscall.ESTALE}
			}
			var mounts []*mount.Info
			for _, mountpoint := range mountpoints {
				mounts = append(mounts, &mount.Info{Mountpoint: mountpoint, Root: "/"})
			}

			got, err := selectBindSource(poolInfo, mounts, target, stat)
			if wantErr {
				gomega.Expect(err).To(gomega.HaveOccurred())
			} else {
				gomega.Expect(err).ToNot(gomega.HaveOccurred())
			}
			gomega.Expect(got).To(gomega.Equal(want))
		},
			ginkgo.Entry("consumer listed before the pool", []string{consumer, pool}, "", "", pool, false),
			ginkgo.Entry("pool listed before a consumer", []string{pool, consumer}, "", "", pool, false),
			ginkgo.Entry("stale consumer", []string{consumer, pool}, "", consumer, pool, false),
			ginkgo.Entry("only a consumer mounted", []string{consumer}, "", "", "", true),
			ginkgo.Entry("target mounts the pool", []string{pool, consumer, target}, pool, "", "", false),
			ginkgo.Entry("target mounts a consumer", []string{pool, consumer, target}, consumer, "", "", true),
			ginkgo.Entry("stale target", []string{pool, target}, pool, target, "", true),
		)
	})
})

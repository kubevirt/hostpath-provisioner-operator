/*
Copyright the hostpath provisioner operator Authors.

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
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-logr/logr"
	mount "github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"
)

var (
	runQuotaCommand = func(command string, args ...string) error {
		log.V(3).Info("Running filesystem quota command", "command", command, "args", args)
		out, err := exec.Command(command, args...).CombinedOutput()
		if err != nil {
			log.Error(err, "Failed to run filesystem quota command", "command", command, "args", args, "output", string(out))
			return fmt.Errorf("failed to run %s %q: %w (output: %q)", command, args, err, out)
		}
		log.V(3).Info("Filesystem quota command completed", "command", command, "args", args, "output", string(out))
		return nil
	}

	// Commands enter the host mount namespace; chroot alone does not change namespaces.
	hostQuotaCommand = func(hostPath string, run func(string, ...string) error) func(string, ...string) error {
		return func(command string, args ...string) error {
			// Use the target process's root mount, not the container's /host bind.
			// nsenter opens root and working-directory paths before switching namespaces.
			hostRoot := filepath.Join(hostPath, "proc/1/root")
			prefix := []string{"--mount=" + filepath.Join(hostPath, "proc/1/ns/mnt"), "--root=" + hostRoot, "--wd=" + hostRoot, "--", command}
			return run("/usr/bin/nsenter", append(prefix, args...)...)
		}
	}
)

func readQuotaMounts(path string) ([]*mount.Info, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return mount.GetMountsFromReader(f, nil)
}

func supportsProjectQuota(fsType string) bool {
	return fsType == "ext4" || fsType == "xfs"
}

func quotaEnabled(mountInfo *mount.Info) bool {
	options := strings.Split(mountInfo.VFSOptions+","+mountInfo.Options, ",")
	enabled := false
	for _, option := range options {
		switch option {
		case "prjquota", "pquota":
			enabled = true
		case "noquota", "pqnoenforce":
			return false
		}
	}
	return enabled
}

func pathWithin(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && filepath.IsLocal(rel)
}

func isCSIStagingPath(path string) bool {
	clean := filepath.Clean(path)
	const marker = "/plugins/kubernetes.io/csi/"
	idx := strings.Index(clean, marker)
	if idx == -1 {
		return false
	}
	parts := strings.Split(clean[idx+len(marker):], "/")
	// kubelet always constructs <driver-name>/<vol-id-hash>/globalmount[/<subpath>]
	return len(parts) >= 3 && parts[0] != "" && parts[1] != "" && parts[2] == "globalmount"
}

// Keep only this pool's staging mount. Leave other devices and pod binds alone.
func findCSIStagingMount(hostMounts []*mount.Info, sourceMountInfo *mount.Info) (*mount.Info, error) {
	var stagingMountInfo *mount.Info
	for _, mountInfo := range hostMounts {
		if mountInfo.Major != sourceMountInfo.Major || mountInfo.Minor != sourceMountInfo.Minor || mountInfo.FSType != sourceMountInfo.FSType ||
			mountInfo.Root != "/" || !isCSIStagingPath(mountInfo.Mountpoint) {
			continue
		}
		if stagingMountInfo != nil {
			return nil, fmt.Errorf("cannot choose a unique CSI staging mount for pool device %d:%d", sourceMountInfo.Major, sourceMountInfo.Minor)
		}
		stagingMountInfo = mountInfo
	}
	return stagingMountInfo, nil
}

// quotaMountPlan lists the filesystem root first, then bind mounts in parent-first order.
func quotaMountPlan(hostMounts []*mount.Info, sourceMountInfo *mount.Info) ([]*mount.Info, error) {
	hostMountPlan, err := getHostMountPlan(hostMounts, sourceMountInfo)
	if err != nil {
		return nil, err
	}
	// Never detach an unrelated filesystem nested inside this pool.
	for _, mountInfo := range hostMounts {
		for _, poolMountInfo := range hostMountPlan {
			if mountInfo.Major == sourceMountInfo.Major && mountInfo.Minor == sourceMountInfo.Minor {
				continue
			}
			if pathWithin(mountInfo.Mountpoint, poolMountInfo.Mountpoint) {
				return nil, fmt.Errorf("unrelated mount %s is nested under pool mount %s", mountInfo.Mountpoint, poolMountInfo.Mountpoint)
			}
		}
	}
	// Parent paths are shorter than their children, so restore them first.
	// Unmounting uses the reverse order; the string comparison breaks length ties.
	sort.Slice(hostMountPlan, func(i, j int) bool {
		if len(hostMountPlan[i].Mountpoint) != len(hostMountPlan[j].Mountpoint) {
			return len(hostMountPlan[i].Mountpoint) < len(hostMountPlan[j].Mountpoint)
		}
		return hostMountPlan[i].Mountpoint < hostMountPlan[j].Mountpoint
	})
	rootIndex := getRootIndexForHostMountPlan(hostMountPlan)
	// Without a full filesystem mount, we cannot rebuild all binds from their Root paths.
	if rootIndex == -1 {
		return nil, fmt.Errorf("cannot find an independent full filesystem mount for device %d:%d", sourceMountInfo.Major, sourceMountInfo.Minor)
	}
	rootMountInfo := hostMountPlan[rootIndex]
	// Shift the earlier entries right to put the filesystem mount first.
	// For example: [bindA, root, bindB] becomes [root, bindA, bindB].
	copy(hostMountPlan[1:rootIndex+1], hostMountPlan[:rootIndex])
	hostMountPlan[0] = rootMountInfo
	return hostMountPlan, nil
}

// Collect the pool filesystem's mounts and reject mounts that cannot be restored safely.
func getHostMountPlan(hostMounts []*mount.Info, sourceMountInfo *mount.Info) ([]*mount.Info, error) {
	var hostMountPlan []*mount.Info
	// Track mountpoint paths so duplicate entries (stacked mounts) are rejected.
	seen := map[string]bool{}
	for _, mountInfo := range hostMounts {
		if mountInfo.Major != sourceMountInfo.Major || mountInfo.Minor != sourceMountInfo.Minor {
			continue
		}
		if mountInfo.Mountpoint == "/" {
			return nil, fmt.Errorf("refusing to change quotas on the node root filesystem")
		}
		if strings.Contains(","+mountInfo.Options+",", ",ro,") {
			return nil, fmt.Errorf("read-only pool mount %s requires manual quota preparation", mountInfo.Mountpoint)
		}
		if seen[mountInfo.Mountpoint] {
			return nil, fmt.Errorf("stacked mounts at %s require manual quota preparation", mountInfo.Mountpoint)
		}
		seen[mountInfo.Mountpoint] = true
		hostMountPlan = append(hostMountPlan, mountInfo)
	}
	return hostMountPlan, nil
}

// Choose an independent full filesystem mount, preferring CSI staging.
func getRootIndexForHostMountPlan(hostMountPlan []*mount.Info) int {
	rootIndex := -1
	for i, candidateMountInfo := range hostMountPlan {
		// Root == "/" exposes the whole backing filesystem, rather than a subdirectory.
		// It does not mean the mountpoint is the node's root directory.
		if candidateMountInfo.Root != "/" {
			continue
		}
		nested := false
		for j, otherMountInfo := range hostMountPlan {
			// The base mount must be accessible without restoring another pool bind first.
			if i != j && pathWithin(candidateMountInfo.Mountpoint, otherMountInfo.Mountpoint) {
				nested = true
				break
			}
		}
		if nested {
			continue
		}
		// Use the first whole filesystem mount if there is no CSI staging mount.
		if rootIndex == -1 {
			rootIndex = i
		}
		// Mount the disk back at staging first so CSI can use it for new pods.
		// Then rebuild the bind mounts from staging.
		if isCSIStagingPath(candidateMountInfo.Mountpoint) {
			rootIndex = i
			break
		}
	}
	return rootIndex
}

func quotaMountOptions(mountInfo *mount.Info, enable bool) string {
	var options []string
	seen := map[string]bool{}
	for _, option := range strings.Split(mountInfo.Options+","+mountInfo.VFSOptions, ",") {
		if enable && (option == "noquota" || option == "pqnoenforce" || option == "pquota" || option == "prjquota") {
			continue
		}
		if option != "" && !seen[option] {
			seen[option] = true
			options = append(options, option)
		}
	}
	if enable {
		options = append(options, "prjquota")
	}
	return strings.Join(options, ",")
}

func restoreQuotaMount(mountInfo, rootMountInfo *mount.Info, device string, enable bool, run func(string, ...string) error) error {
	if mountInfo == rootMountInfo {
		options := quotaMountOptions(mountInfo, enable)
		log.Info("Restoring pool filesystem mount", "device", device, "target", mountInfo.Mountpoint, "filesystem", mountInfo.FSType, "options", options, "enableQuota", enable)
		return run("/usr/bin/mount", "-t", mountInfo.FSType, "-o", options, device, mountInfo.Mountpoint)
	}
	// Root is the directory inside the filesystem, not a path on the node.
	source := filepath.Join(rootMountInfo.Mountpoint, strings.TrimPrefix(mountInfo.Root, "/"))
	log.Info("Restoring pool bind mount", "source", source, "target", mountInfo.Mountpoint, "options", mountInfo.Options)
	if err := run("/usr/bin/mount", "--bind", source, mountInfo.Mountpoint); err != nil {
		return err
	}
	return run("/usr/bin/mount", "-o", "remount,bind,"+mountInfo.Options, mountInfo.Mountpoint)
}

// Unmount children first and return only the mounts actually removed, even on failure.
// The caller must restore this list in reverse order before returning.
func unmountQuotaMounts(mountPlan []*mount.Info, namespace string, run func(string, ...string) error) ([]*mount.Info, error) {
	var unmountedMounts []*mount.Info
	for i := len(mountPlan) - 1; i >= 0; i-- {
		mountInfo := mountPlan[i]
		log.Info("Unmounting pool mount", "namespace", namespace, "target", mountInfo.Mountpoint, "filesystemRoot", mountInfo.Root)
		if err := run("/usr/bin/umount", mountInfo.Mountpoint); err != nil {
			return unmountedMounts, err
		}
		unmountedMounts = append(unmountedMounts, mountInfo)
		log.Info("Unmounted pool mount", "namespace", namespace, "target", mountInfo.Mountpoint)
	}
	return unmountedMounts, nil
}

// Restore the filesystem before its binds. If a parent cannot be restored, leave
// its children alone so they cannot accidentally expose directories on the node root.
func restoreHostQuotaMounts(unmountedMounts []*mount.Info, filesystemMountInfo *mount.Info, device string, enableQuota bool, run func(string, ...string) error) (err error) {
	log.Info("Restoring detached host pool mounts", "device", device, "mountCount", len(unmountedMounts), "enableQuota", enableQuota)
	var failedPaths []string
	for i := len(unmountedMounts) - 1; i >= 0; i-- {
		mountInfo := unmountedMounts[i]
		blocked := false
		for _, failed := range failedPaths {
			if failed == filesystemMountInfo.Mountpoint || pathWithin(mountInfo.Mountpoint, failed) {
				blocked = true
			}
		}
		if blocked {
			log.Info("Skipping mount restoration because its filesystem or parent failed to restore", "device", device, "target", mountInfo.Mountpoint, "failedPaths", failedPaths)
			continue
		}
		if restoreErr := restoreQuotaMount(mountInfo, filesystemMountInfo, device, enableQuota, run); restoreErr != nil {
			log.Error(restoreErr, "Failed to restore pool mount", "device", device, "target", mountInfo.Mountpoint, "enableQuota", enableQuota)
			err = errors.Join(err, fmt.Errorf("failed to restore mount %s: %w", mountInfo.Mountpoint, restoreErr))
			// If the quota mount fails, try the saved options to restore availability.
			if mountInfo != filesystemMountInfo || !enableQuota || restoreQuotaMount(mountInfo, filesystemMountInfo, device, false, run) != nil {
				failedPaths = append(failedPaths, mountInfo.Mountpoint)
				continue
			}
			log.Info("Restored pool filesystem using original options after quota mount failed", "device", device, "target", mountInfo.Mountpoint)
		}
		if propagationErr := restoreQuotaPropagation(mountInfo, run); propagationErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to restore mount propagation for %s: %w", mountInfo.Mountpoint, propagationErr))
		}
	}
	return err
}

// withQuotaMountsDetached always tries to restore mounts, including after partial failure.
func withQuotaMountsDetached(hostMountPlan []*mount.Info, device string, run func(string, ...string) error, prepare func() error) (err error) {
	unmountedMounts, unmountErr := unmountQuotaMounts(hostMountPlan, "host", run)
	enableQuota := false
	defer func() {
		err = errors.Join(err, restoreHostQuotaMounts(unmountedMounts, hostMountPlan[0], device, enableQuota, run))
	}()
	if unmountErr != nil {
		return unmountErr
	}
	log.Info("Preparing project quotas with host pool mounts detached", "device", device)
	if err := prepare(); err != nil {
		log.Error(err, "Failed to prepare project quotas; restoring saved mounts", "device", device)
		return err
	}
	log.Info("Project quota preparation completed; restoring mounts with prjquota", "device", device)
	enableQuota = true
	return nil
}

// Check every process namespace: an invisible bind still keeps the filesystem mounted.
func quotaDeviceUnmounted(hostPath string, sourceMountInfo *mount.Info) error {
	paths, err := filepath.Glob(filepath.Join(hostPath, "proc/[0-9]*/mountinfo"))
	if err != nil || len(paths) == 0 {
		return fmt.Errorf("cannot inspect host mount namespaces: %v", err)
	}
	log.V(3).Info("Checking remaining pool mounts across process namespaces", "majorMinor", fmt.Sprintf("%d:%d", sourceMountInfo.Major, sourceMountInfo.Minor), "processCount", len(paths))
	for _, path := range paths {
		infos, err := readQuotaMounts(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to inspect %s: %w", path, err)
		}
		for _, mountInfo := range infos {
			if mountInfo.Major == sourceMountInfo.Major && mountInfo.Minor == sourceMountInfo.Minor {
				log.Info("Pool device still has a mount reference; refusing offline quota changes", "mountinfoPath", path, "target", mountInfo.Mountpoint, "device", mountInfo.Source, "majorMinor", fmt.Sprintf("%d:%d", sourceMountInfo.Major, sourceMountInfo.Minor))
				return fmt.Errorf("device %d:%d is still mounted at %s in %s; coordinate quota preparation with the backing CSI driver", sourceMountInfo.Major, sourceMountInfo.Minor, mountInfo.Mountpoint, path)
			}
		}
	}
	return nil
}

// Isolate only the parents of mounts we will detach, without recursively changing
// /host or its shared submounts. The container still receives upstream mount changes.
func isolateQuotaUnmountParents(all, plan []*mount.Info, hostPath string, system filesystemMountOps) error {
	byID := make(map[int]*mount.Info, len(all))
	for _, mountInfo := range all {
		byID[mountInfo.ID] = mountInfo
	}
	parents := map[int]*mount.Info{}
	for _, mountInfo := range plan {
		parentMountInfo, ok := byID[mountInfo.Parent]
		if !ok {
			return fmt.Errorf("cannot find parent mount %d for container source %s", mountInfo.Parent, mountInfo.Mountpoint)
		}
		if strings.Contains(parentMountInfo.Optional, "shared:") {
			if pathWithin(parentMountInfo.Mountpoint, hostPath) {
				return fmt.Errorf("refusing to change propagation of host-root mount %s", parentMountInfo.Mountpoint)
			}
			parents[parentMountInfo.ID] = parentMountInfo
		}
	}
	if len(parents) == 0 {
		return nil
	}

	// Never change the node's root propagation if the process is in the host namespace.
	var currentNS, hostNS unix.Stat_t
	if err := system.stat("/proc/self/ns/mnt", &currentNS); err != nil {
		return fmt.Errorf("failed to identify container mount namespace: %w", err)
	}
	if err := system.stat(filepath.Join(hostPath, "proc/1/ns/mnt"), &hostNS); err != nil {
		return fmt.Errorf("failed to identify host mount namespace: %w", err)
	}
	if currentNS.Dev == hostNS.Dev && currentNS.Ino == hostNS.Ino {
		return fmt.Errorf("refusing to isolate mount parents in the host mount namespace")
	}

	ordered := make([]*mount.Info, 0, len(parents))
	for _, parentMountInfo := range parents {
		ordered = append(ordered, parentMountInfo)
	}
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i].Mountpoint) < len(ordered[j].Mountpoint) })
	for _, parentMountInfo := range ordered {
		log.Info("Configuring container mount parent to receive upstream changes before quota setup", "target", parentMountInfo.Mountpoint, "originalPropagation", parentMountInfo.Optional)
		// Keep external container parents one-way for this process; do not recursively change /host.
		if err := system.runLocal("/usr/bin/mount", "--make-slave", parentMountInfo.Mountpoint); err != nil {
			return fmt.Errorf("failed to isolate container mount parent %s: %w", parentMountInfo.Mountpoint, err)
		}
	}

	// Every shared parent is now isolated. Keep the original records for restoration.
	return nil
}

func restoreQuotaPropagation(mountInfo *mount.Info, run func(string, ...string) error) error {
	var flags []string
	// Establish the upstream relationship before allowing the mount to share changes downstream.
	if strings.Contains(mountInfo.Optional, "master:") {
		flags = append(flags, "--make-slave")
	}
	if strings.Contains(mountInfo.Optional, "shared:") {
		flags = append(flags, "--make-shared")
	}
	if strings.Contains(mountInfo.Optional, "unbindable") {
		flags = append(flags, "--make-unbindable")
	}
	if len(flags) == 0 {
		flags = append(flags, "--make-private")
	}
	// util-linux applies these propagation changes in order within one command.
	log.V(3).Info("Restoring mount propagation", "target", mountInfo.Mountpoint, "flags", flags)
	args := append(flags, mountInfo.Mountpoint)
	return run("/usr/bin/mount", args...)
}

func lockFilesystemQuotaSetup(hostPath string, sourceMountInfo *mount.Info) (func(), error) {
	lockDir := filepath.Join(hostPath, "run/lock/hpp-project-quota")
	if err := os.MkdirAll(lockDir, 0750); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(lockDir, fmt.Sprintf("%d-%d", sourceMountInfo.Major, sourceMountInfo.Minor)), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	// Serialize setup across mounter processes using the same node filesystem.
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("another mounter is preparing quotas for %d:%d: %w", sourceMountInfo.Major, sourceMountInfo.Minor, err)
	}
	return func() {
		unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		lock.Close()
	}, nil
}

// Keep host operations replaceable so the complete flow can be tested without mounting disks.
type filesystemMountOps struct {
	readMounts     func(string) ([]*mount.Info, error)
	stat           func(string, *unix.Stat_t) error
	runLocal       func(string, ...string) error
	runHost        func(string, ...string) error
	lock           func() (func(), error)
	checkUnmounted func() error
}

// Run quota setup with real host operations; unit tests use fake operations.
// Mount plans are temporary and used only to restore paths detached by this call.
func enableFilesystemPoolQuota(sourcePath, hostPath string, sourceMountInfo *mount.Info) error {
	return enableFilesystemPoolQuotaWithOps(sourcePath, hostPath, sourceMountInfo, filesystemMountSystem(hostPath, sourceMountInfo))
}

func filesystemMountSystem(hostPath string, sourceMountInfo *mount.Info) filesystemMountOps {
	return filesystemMountOps{
		readMounts:     readQuotaMounts,
		stat:           unix.Stat,
		runLocal:       runQuotaCommand,
		runHost:        hostQuotaCommand(hostPath, runQuotaCommand),
		lock:           func() (func(), error) { return lockFilesystemQuotaSetup(hostPath, sourceMountInfo) },
		checkUnmounted: func() error { return quotaDeviceUnmounted(hostPath, sourceMountInfo) },
	}
}

// Rdev identifies the block device itself; Dev would identify the filesystem
// containing the device node, which is usually /dev and is not the pool.
func matchesPoolDevice(deviceInfo *unix.Stat_t, sourceMountInfo *mount.Info) bool {
	return deviceInfo.Mode&unix.S_IFMT == unix.S_IFBLK &&
		int(unix.Major(uint64(deviceInfo.Rdev))) == sourceMountInfo.Major &&
		int(unix.Minor(uint64(deviceInfo.Rdev))) == sourceMountInfo.Minor
}

// Check device identity, host tools, and namespace visibility before removing any mounts.
func checkQuotaPrerequisites(hostPath, device string, sourceMountInfo *mount.Info, hostMountPlan []*mount.Info, system filesystemMountOps) (uint64, string, error) {
	var deviceInfo unix.Stat_t
	if err := system.stat(filepath.Join(hostPath, device), &deviceInfo); err != nil {
		return 0, "", fmt.Errorf("failed to stat pool device %s: %w", device, err)
	}
	if !matchesPoolDevice(&deviceInfo, sourceMountInfo) {
		return 0, "", fmt.Errorf("mount source %s does not match pool block device", device)
	}
	commands := []string{"/usr/bin/mount", "/usr/bin/umount", "/usr/bin/findmnt"}
	log.V(3).Info("Checking quota tools in host namespace", "commands", commands)
	for _, command := range commands {
		if err := system.runHost("/usr/bin/test", "-x", command); err != nil {
			return 0, "", err
		}
	}
	var tune2fsPath string
	if sourceMountInfo.FSType == "ext4" {
		var err error
		tune2fsPath, err = findCommandPath("tune2fs", func(path string) error {
			return system.runHost("/usr/bin/test", "-f", path, "-a", "-x", path)
		})
		if err != nil {
			return 0, "", fmt.Errorf("failed to find tune2fs on host: %w", err)
		}
	}
	// The host command must see the same mountpoints as the mount table we saved.
	for _, mountInfo := range hostMountPlan {
		if err := system.runHost("/usr/bin/findmnt", "--mountpoint", mountInfo.Mountpoint, "--noheadings", "--output", "TARGET"); err != nil {
			return 0, "", fmt.Errorf("host command cannot see planned mount %s: %w", mountInfo.Mountpoint, err)
		}
	}
	return uint64(deviceInfo.Rdev), tune2fsPath, nil
}

// Save the container source and nested binds, then prevent their unmounts from
// propagating back to the host. No mounts are removed here.
func prepareContainerQuotaUnmounts(sourcePath, hostPath string, sourceMountInfo *mount.Info, system filesystemMountOps) ([]*mount.Info, error) {
	containerMounts, err := system.readMounts("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	containerMountPlan, err := containerQuotaMountPlan(containerMounts, sourcePath, sourceMountInfo)
	if err != nil {
		return nil, err
	}
	if err := isolateQuotaUnmountParents(containerMounts, containerMountPlan, hostPath, system); err != nil {
		return nil, err
	}
	return containerMountPlan, nil
}

// Build a parent-first list without changing any mounts or propagation settings.
func containerQuotaMountPlan(containerMounts []*mount.Info, sourcePath string, sourceMountInfo *mount.Info) ([]*mount.Info, error) {
	var containerMountPlan []*mount.Info
	seenPaths := map[string]bool{}
	for _, mountInfo := range containerMounts {
		if !pathWithin(mountInfo.Mountpoint, sourcePath) {
			continue
		}
		if mountInfo.Major != sourceMountInfo.Major || mountInfo.Minor != sourceMountInfo.Minor {
			return nil, fmt.Errorf("unrelated mount %s is nested under %s", mountInfo.Mountpoint, sourcePath)
		}
		if seenPaths[mountInfo.Mountpoint] {
			return nil, fmt.Errorf("stacked container mounts at %s require manual quota preparation", mountInfo.Mountpoint)
		}
		seenPaths[mountInfo.Mountpoint] = true
		containerMountPlan = append(containerMountPlan, mountInfo)
	}
	if !seenPaths[filepath.Clean(sourcePath)] {
		return nil, fmt.Errorf("cannot find mounter source mount %s", sourcePath)
	}
	// Restore parents first; unmountQuotaMounts removes them in the reverse order.
	sort.Slice(containerMountPlan, func(i, j int) bool {
		return len(containerMountPlan[i].Mountpoint) < len(containerMountPlan[j].Mountpoint)
	})
	return containerMountPlan, nil
}

// Rebuild only the container binds we removed, after the host filesystem is back.
func restoreContainerQuotaMounts(unmountedMounts []*mount.Info, hostFilesystemPath string, sourceMountInfo *mount.Info, system filesystemMountOps) (err error) {
	log.Info("Restoring detached container source mounts", "mountCount", len(unmountedMounts))
	for i := len(unmountedMounts) - 1; i >= 0; i-- {
		mountInfo := unmountedMounts[i]
		// Root is this bind's directory within the pool, e.g. / or /some/subdirectory.
		bindSource := filepath.Join(hostFilesystemPath, strings.TrimPrefix(mountInfo.Root, "/"))
		var current unix.Stat_t
		// Never bind the empty directory underneath a host filesystem that failed to return.
		if statErr := system.stat(bindSource, &current); statErr != nil || int(unix.Major(uint64(current.Dev))) != sourceMountInfo.Major || int(unix.Minor(uint64(current.Dev))) != sourceMountInfo.Minor {
			err = errors.Join(err, fmt.Errorf("refusing to restore container bind from unavailable pool %s (stat: %v)", bindSource, statErr))
			continue
		}
		log.Info("Restoring container source bind mount", "source", bindSource, "target", mountInfo.Mountpoint, "options", mountInfo.Options)
		if restoreErr := system.runLocal("/usr/bin/mount", "--bind", bindSource, mountInfo.Mountpoint); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to restore container source %s: %w", mountInfo.Mountpoint, restoreErr))
			continue
		}
		if restoreErr := system.runLocal("/usr/bin/mount", "-o", "remount,bind,"+mountInfo.Options, mountInfo.Mountpoint); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to restore container mount options for %s: %w", mountInfo.Mountpoint, restoreErr))
		}
		if restoreErr := restoreQuotaPropagation(mountInfo, system.runLocal); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to restore container propagation for %s: %w", mountInfo.Mountpoint, restoreErr))
		}
	}
	return err
}

// Release container binds before host setup and restore every bind removed,
// including when unmounting or setup fails partway through.
func withContainerQuotaMountsDetached(containerMountPlan []*mount.Info, hostFilesystemPath string, sourceMountInfo *mount.Info, system filesystemMountOps, prepare func() error) (err error) {
	unmountedMounts, unmountErr := unmountQuotaMounts(containerMountPlan, "container", system.runLocal)
	defer func() {
		err = errors.Join(err, restoreContainerQuotaMounts(unmountedMounts, hostFilesystemPath, sourceMountInfo, system))
	}()
	if unmountErr != nil {
		return unmountErr
	}
	return prepare()
}

// Enable filesystem features only after every namespace has released the device.
func prepareQuotaDevice(hostPath, device, tune2fsPath string, sourceMountInfo *mount.Info, expectedDevice uint64, system filesystemMountOps) error {
	if err := system.checkUnmounted(); err != nil {
		return err
	}
	// Recheck after unmounting: a disappeared or reused path must not target another disk.
	var current unix.Stat_t
	if statErr := system.stat(filepath.Join(hostPath, device), &current); statErr != nil || uint64(current.Rdev) != expectedDevice || current.Mode&unix.S_IFMT != unix.S_IFBLK {
		return fmt.Errorf("pool device %s changed while unmounting (stat: %v)", device, statErr)
	}
	if sourceMountInfo.FSType == "ext4" {
		log.Info("Enabling ext4 project and quota features on unmounted device", "device", device)
		return tune2fsCommand(tune2fsPath, device, system.runHost)
	}
	// XFS initializes quota accounting on the next full mount with prjquota.
	log.Info("XFS device is ready to mount with project quota accounting", "device", device)
	return nil
}

// Reread the host mount table to confirm the restored filesystem enforces project quotas.
func verifyQuotaMount(hostPath string, filesystemMountInfo *mount.Info, system filesystemMountOps) error {
	log.Info("Verifying project quota mount options", "device", filesystemMountInfo.Source, "target", filesystemMountInfo.Mountpoint)
	hostMounts, err := system.readMounts(filepath.Join(hostPath, "proc/1/mountinfo"))
	if err != nil {
		return err
	}
	var restoredMountInfo *mount.Info
	for _, mountInfo := range hostMounts {
		if mountInfo.Mountpoint != filesystemMountInfo.Mountpoint {
			continue
		}
		// Two mounts at the same path could hide the wrong filesystem underneath.
		if restoredMountInfo != nil {
			return fmt.Errorf("stacked mounts at restored filesystem path %s", filesystemMountInfo.Mountpoint)
		}
		restoredMountInfo = mountInfo
	}
	// The staging directory still exists when the pool is unmounted.
	// Check that the pool filesystem came back, not the node filesystem underneath it.
	if restoredMountInfo != nil && (restoredMountInfo.Major != filesystemMountInfo.Major || restoredMountInfo.Minor != filesystemMountInfo.Minor ||
		restoredMountInfo.FSType != filesystemMountInfo.FSType || restoredMountInfo.Root != filesystemMountInfo.Root) {
		return fmt.Errorf("restored filesystem at %s does not match the saved pool mount", filesystemMountInfo.Mountpoint)
	}
	if restoredMountInfo != nil && quotaEnabled(restoredMountInfo) {
		return nil
	}
	return fmt.Errorf("project quotas are missing after mounting %s", filesystemMountInfo.Source)
}

// Coordinate setup in order: inspect, check, detach, prepare, restore, and verify.
// Deferred restoration also runs when any step fails partway through.
func enableFilesystemPoolQuotaWithOps(sourcePath, hostPath string, sourceMountInfo *mount.Info, system filesystemMountOps) (err error) {
	logger := log.WithValues("sourcePath", sourcePath, "hostPath", hostPath, "filesystem", sourceMountInfo.FSType, "majorMinor", fmt.Sprintf("%d:%d", sourceMountInfo.Major, sourceMountInfo.Minor))
	defer func() {
		if err != nil {
			logger.Error(err, "Filesystem pool quota setup failed")
		}
	}()
	logger.V(3).Info("Checking filesystem pool project quotas", "options", sourceMountInfo.Options, "superOptions", sourceMountInfo.VFSOptions)
	if !supportsProjectQuota(sourceMountInfo.FSType) {
		logger.V(3).Info("Skipping quota setup for unsupported filesystem")
		return nil
	}
	if !filepath.IsAbs(sourcePath) || filepath.Clean(sourcePath) == "/" {
		return fmt.Errorf("invalid pool source mount %q", sourcePath)
	}
	unlock, err := system.lock()
	if err != nil {
		return err
	}
	defer unlock()

	// Inspect the host first: pools on the node root are skipped, as are enabled quotas.
	hostMounts, err := system.readMounts(filepath.Join(hostPath, "proc/1/mountinfo"))
	if err != nil {
		return fmt.Errorf("failed to inspect host mounts: %w", err)
	}
	for _, mountInfo := range hostMounts {
		if mountInfo.Mountpoint == "/" && mountInfo.Major == sourceMountInfo.Major && mountInfo.Minor == sourceMountInfo.Minor {
			logger.Info("Skipping project quota setup for pool on node root filesystem")
			return nil
		}
	}
	if quotaEnabled(sourceMountInfo) {
		logger.V(3).Info("Project quotas are already enabled; skipping mount changes")
		return nil
	}
	return configureFilesystemPoolQuota(logger, sourcePath, hostPath, sourceMountInfo, hostMounts, system)
}

// Validate and save both mount plans before detaching anything, then prepare
// quotas with the container and host mounts released in that order.
func configureFilesystemPoolQuota(logger logr.Logger, sourcePath, hostPath string, sourceMountInfo *mount.Info, hostMounts []*mount.Info, system filesystemMountOps) error {
	logger.Info("Starting filesystem pool project quota setup")
	hostMountPlan, err := quotaMountPlan(hostMounts, sourceMountInfo)
	if err != nil {
		return err
	}
	// Keep the original mount settings so we can mount the same filesystem again.
	filesystemMountInfo := hostMountPlan[0]
	// RHCOS may prefix the source device with its host-root path.
	device := strings.TrimPrefix(filesystemMountInfo.Source, rhcosPrefix)
	// Log the saved settings to help explain any failures after unmounting.
	logger.Info("Captured filesystem mount for quota-enabled restoration", "device", device, "filesystemMount", filesystemMountInfo.Mountpoint,
		"filesystem", filesystemMountInfo.FSType, "options", filesystemMountInfo.Options, "superOptions", filesystemMountInfo.VFSOptions,
		"propagation", filesystemMountInfo.Optional, "mountCount", len(hostMountPlan))
	for i, mountInfo := range hostMountPlan {
		logger.Info("Saved host pool mount", "restoreOrder", i, "target", mountInfo.Mountpoint, "filesystemRoot", mountInfo.Root, "options", mountInfo.Options, "superOptions", mountInfo.VFSOptions, "propagation", mountInfo.Optional)
	}
	deviceNumber, tune2fsPath, err := checkQuotaPrerequisites(hostPath, device, sourceMountInfo, hostMountPlan, system)
	if err != nil {
		return err
	}
	containerMountPlan, err := prepareContainerQuotaUnmounts(sourcePath, hostPath, sourceMountInfo, system)
	if err != nil {
		return err
	}

	hostFilesystemPath := filepath.Join(hostPath, filesystemMountInfo.Mountpoint)
	return withContainerQuotaMountsDetached(containerMountPlan, hostFilesystemPath, sourceMountInfo, system, func() error {
		// Host mounts must be restored before verification and container restoration.
		if err := withQuotaMountsDetached(hostMountPlan, device, system.runHost, func() error {
			return prepareQuotaDevice(hostPath, device, tune2fsPath, sourceMountInfo, deviceNumber, system)
		}); err != nil {
			return err
		}
		if err := verifyQuotaMount(hostPath, filesystemMountInfo, system); err != nil {
			return err
		}
		logger.Info("Enabled filesystem pool project quotas", "device", device)
		return nil
	})
}

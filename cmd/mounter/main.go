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
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	mount "github.com/moby/sys/mountinfo"
	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

const rhcosPrefix = "/ostree/deploy/rhcos"

var (
	log = logf.Log.WithName("mounter")

	sourceRgx = regexp.MustCompile(`\[(.+)\]`)

	findMntByVolume = func(volumeName string) ([]byte, error) {
		return exec.Command("/usr/bin/findmnt", "-T", fmt.Sprintf("/%s", volumeName), "-J").CombinedOutput()
	}

	findMntBySource = func(source string) ([]byte, error) {
		return exec.Command("/usr/bin/findmnt", "-S", source, "-J").CombinedOutput()
	}

	bindMountCommand = func(source, target string) ([]byte, error) {
		return exec.Command("/usr/bin/mount", "-o", "bind", source, target).CombinedOutput()
	}

	mountDeviceCommandWithFlags = func(source, target string, flags ...string) ([]byte, error) {
		args := append(flags, source, target)
		return exec.Command("/usr/bin/mount", args...).CombinedOutput()
	}

	unmountPathCommand = func(target string) ([]byte, error) {
		return exec.Command("/usr/bin/umount", target).CombinedOutput()
	}

	fsTypeCommand = func(source string) ([]byte, error) {
		return exec.Command("/usr/sbin/blkid", source, "-s", "TYPE", "-o", "value").CombinedOutput()
	}

	lsblkCommand = func(source string) ([]byte, error) {
		return exec.Command("/usr/bin/lsblk", source, "-J").CombinedOutput()
	}

	createXfs = func(source string) ([]byte, error) {
		return exec.Command("/usr/sbin/mkfs.xfs", source).CombinedOutput()
	}

	// Both pool modes enable the same ext4 features. The caller supplies the
	// resolved executable and runner for its host execution environment.
	tune2fsCommand = func(tune2fsPath, source string, run func(string, ...string) error) error {
		return run(tune2fsPath, "-O", "project,quota", "-Q", "prjquota", source)
	}
)

// Search PATH and standard system directories, including sbin when the
// container's restricted PATH is inherited after entering the host root.
// The caller checks executability in the namespace where the command will run.
func findCommandPath(command string, checkExecutable func(string) error) (string, error) {
	directories := append(filepath.SplitList(os.Getenv("PATH")), "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin")
	seen := map[string]bool{}
	for _, directory := range directories {
		if !filepath.IsAbs(directory) {
			continue
		}
		path := filepath.Join(directory, command)
		if seen[path] {
			continue
		}
		seen[path] = true
		if err := checkExecutable(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("cannot find executable %q in PATH or standard system directories", command)
}

// DeviceInfo returns device information returned by lsblk
type DeviceInfo struct {
	Name       string `json:"name"`
	Majmin     string `json:"maj:min"`
	Size       string `json:"size"`
	Type       string `json:"type"`
	Mountpoint string `json:"mountpoint"`
}

// BlockDevices is a list of DeviceInfos from the output of lsblk
type BlockDevices struct {
	Blockdevices []DeviceInfo `json:"blockdevices"`
}

// FindmntInfo contains parsed findmnt -J output.
type FindmntInfo struct {
	Target  string `json:"target"`
	Source  string `json:"source"`
	Fstype  string `json:"fstype"`
	Options string `json:"options"`
}

// FileSystems is a slice of FindmntInfo, used to parse findmnt -J output
type FileSystems struct {
	Filesystems []FindmntInfo `json:"filesystems"`
}

func printVersion() {
	log.Info(fmt.Sprintf("Go Version: %s", runtime.Version()))
	log.Info(fmt.Sprintf("Go OS/Arch: %s/%s", runtime.GOOS, runtime.GOARCH))
}

func main() {
	var (
		sourcePath string
		targetPath string
		hostPath   string
		unmount    bool
	)
	flag.Set("logtostderr", "true")
	flag.StringVar(&sourcePath, "storagePoolPath", "/source", "path the source storagePool is mounted under")
	flag.StringVar(&targetPath, "mountPath", "/", "target path the volume should be mounted on the host")
	flag.StringVar(&hostPath, "hostPath", "/", "path of the host in container")
	flag.BoolVar(&unmount, "unmount", false, "set to have the target path unmounted")

	// Add the zap logger flag set to the CLI. The flag set must
	// be added before calling pflag.Parse().
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)

	flag.Parse()

	// Use a zap logr.Logger implementation. If none of the zap
	// flags are configured (or if the zap flag set is not being
	// used), this defaults to a production zap logger.
	//
	// The logger instantiated here can be changed to any logger
	// implementing the logr.Logger interface. This logger will
	// be propagated through the whole operator, generating
	// uniform and structured logs.
	logf.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	printVersion()

	log.Info("Mounter starting",
		"sourcePath", sourcePath,
		"targetPath", targetPath,
		"hostPath", hostPath,
		"unmount", unmount,
	)

	if unmount {
		for !unmountPath(targetPath, hostPath) {
			time.Sleep(time.Second)
		}
		// Exit only after unmounting is confirmed; never enter the mounting loop.
		return
	}

	// Discover the volume mode once: quota preparation may detach /source later.
	isBlock, err := isBlockDevice(sourcePath)
	if err != nil {
		panic(err)
	}
	var filesystemMountInfo, stagingMountInfo *mount.Info
	if !isBlock {
		// Save the device or NFS path before /source can disappear.
		// Use it again if the target and kubelet bind are unmounted later.
		filesystemMountInfo, stagingMountInfo, err = discoverFilesystemMounts(sourcePath, hostPath)
		if err != nil {
			panic(err)
		}
		// Prepare ext4/XFS quotas once, before entering the mount checks below.
		if err := enableFilesystemPoolQuota(sourcePath, hostPath, filesystemMountInfo); err != nil {
			panic(err)
		}
	}
	i := 0
	for {
		if !isBlock {
			ensureFilesystemPoolMounted(sourcePath, targetPath, hostPath, filesystemMountInfo, stagingMountInfo)
		} else {
			mountBlockVolume(sourcePath, targetPath, hostPath)
		}
		time.Sleep(time.Second)
		i++
		if i%100 == 0 {
			log.Info("Slept 100 seconds")
		}
	}
}

func unmountPath(targetPath, hostPath string) bool {
	exit, err := chroot(hostPath)
	if err != nil {
		panic(err)
	}
	defer func() {
		err := exit()
		if err != nil {
			panic(err)
		}
	}()

	return unmountTargetLayers(targetPath)
}

// Remove every mount stacked at targetPath. A failed lookup or unmount lets
// the caller retry; a parent mount means the target is fully unmounted.
func unmountTargetLayers(targetPath string) bool {
	for {
		// findmnt -T returns the containing filesystem even after the target is unmounted.
		mounts, err := lookupFindmntInfoByVolume(targetPath)
		if err != nil {
			log.Error(err, "failed to determine whether target is mounted", "path", targetPath)
			return false
		}
		if len(mounts) != 1 {
			log.Error(fmt.Errorf("expected one mount entry, got %d", len(mounts)),
				"unable to determine whether target is mounted", "path", targetPath)
			return false
		}
		if filepath.Clean(mounts[0].Target) != filepath.Clean(targetPath) {
			log.Info("Target is fully unmounted", "targetPath", targetPath)
			return true
		}

		log.Info("Attempting to unmount target layer", "targetPath", targetPath)
		out, err := unmountPathCommand(targetPath)
		if err != nil {
			log.Error(err, "failed to unmount target", "path", targetPath, "output", string(out))
			return false
		}
		// The next lookup checks whether another layer was exposed at this same path.
	}
}

// Use the device or NFS export for a whole filesystem.
// A local subdirectory needs a bind so we do not expose the rest of the disk.
func filesystemMountSource(sourceMountInfo *mount.Info) (string, bool) {
	if sourceMountInfo.FSType == "nfs" || sourceMountInfo.FSType == "nfs4" {
		// Root tells us which directory inside the NFS export this mount exposes.
		export := strings.TrimRight(sourceMountInfo.Source, "/")
		if directory := strings.Trim(sourceMountInfo.Root, "/"); directory != "" {
			export += "/" + directory
		} else if strings.HasSuffix(export, ":") {
			export += "/"
		}
		return export, true
	}
	device := strings.TrimPrefix(sourceMountInfo.Source, rhcosPrefix)
	return device, sourceMountInfo.Root == "/" && filepath.IsAbs(device)
}

// Save the storage behind /source and its CSI staging mount before changing any mounts.
func discoverFilesystemMounts(sourcePath, hostPath string) (*mount.Info, *mount.Info, error) {
	mounts, err := readQuotaMounts("/proc/self/mountinfo")
	if err != nil {
		return nil, nil, err
	}
	var sourceMountInfo *mount.Info
	for _, mountInfo := range mounts {
		if mountInfo.Mountpoint == filepath.Clean(sourcePath) {
			sourceMountInfo = mountInfo
			break
		}
	}
	if sourceMountInfo == nil {
		return nil, nil, fmt.Errorf("cannot find pool source mount %s", sourcePath)
	}
	hostMounts, err := readQuotaMounts(filepath.Join(hostPath, "proc/1/mountinfo"))
	if err != nil {
		return nil, nil, err
	}
	stagingMountInfo, err := findCSIStagingMount(hostMounts, sourceMountInfo)
	if err != nil {
		return nil, nil, err
	}
	mountSource, _ := filesystemMountSource(sourceMountInfo)
	log.Info("Located filesystem pool source for subsequent mounts", "source", mountSource, "filesystem", sourceMountInfo.FSType)
	if stagingMountInfo != nil {
		log.Info("Saved CSI staging mount for recovery", "stagingPath", stagingMountInfo.Mountpoint, "source", stagingMountInfo.Source, "filesystem", stagingMountInfo.FSType,
			"options", stagingMountInfo.Options, "superOptions", stagingMountInfo.VFSOptions)
	}
	return sourceMountInfo, stagingMountInfo, nil
}

// Check staging and the pool target on each loop. A failed staging repair must
// not prevent us from mounting the pool target; both are retried on the next loop.
func ensureFilesystemPoolMounted(sourcePath, targetPath, hostPath string, sourceMountInfo, stagingMountInfo *mount.Info) {
	if stagingMountInfo != nil {
		if err := mountFilesystemTarget(stagingMountInfo, stagingMountInfo.Mountpoint, hostPath, filesystemMountSystem(hostPath, stagingMountInfo)); err != nil {
			log.Error(err, "failed to restore CSI staging mount; will retry", "stagingPath", stagingMountInfo.Mountpoint)
		}
	}
	if err := mountFileSystemVolume(sourcePath, targetPath, hostPath, sourceMountInfo); err != nil {
		log.Error(err, "failed to mount filesystem pool; will retry", "targetPath", targetPath)
	}
}

func mountFileSystemVolume(sourcePath, targetPath, hostPath string, sourceMountInfo *mount.Info) error {
	if _, direct := filesystemMountSource(sourceMountInfo); !direct {
		// Bind only this directory, rather than mounting the whole disk.
		sourceInfo, err := os.Stat(sourcePath)
		if err != nil {
			return err
		}
		bindMountPathOnHost(sourceMountInfo, sourceInfo, targetPath, hostPath)
		return nil
	}
	return mountFilesystemTarget(sourceMountInfo, targetPath, hostPath, filesystemMountSystem(hostPath, sourceMountInfo))
}

// Mount the device or NFS export at the target using its original settings.
// If the target is already mounted, check that it belongs to this pool.
func mountFilesystemTarget(sourceMountInfo *mount.Info, targetPath, hostPath string, system filesystemMountOps) error {
	mountSource, direct := filesystemMountSource(sourceMountInfo)
	if !direct {
		return fmt.Errorf("filesystem source %s requires a directory bind", sourceMountInfo.Source)
	}
	network := sourceMountInfo.FSType == "nfs" || sourceMountInfo.FSType == "nfs4"
	// Only one mounter may check and mount this filesystem at a time.
	unlock, err := system.lock()
	if err != nil {
		return err
	}
	defer unlock()
	mounts, err := system.readMounts(filepath.Join(hostPath, "proc/1/mountinfo"))
	if err != nil {
		return err
	}
	// Do not mount the node's root disk as a whole storage pool.
	for _, mountInfo := range mounts {
		if !network && mountInfo.Mountpoint == "/" && mountInfo.Major == sourceMountInfo.Major && mountInfo.Minor == sourceMountInfo.Minor {
			return fmt.Errorf("refusing to mount the node root device as a whole filesystem pool")
		}
	}
	var targetMountInfo *mount.Info
	// Check the target itself. A mount on its parent does not count.
	for _, mountInfo := range mounts {
		if filepath.Clean(mountInfo.Mountpoint) != filepath.Clean(targetPath) {
			continue
		}
		if targetMountInfo != nil {
			return fmt.Errorf("target %s has stacked mounts; refusing to replace them", targetPath)
		}
		targetMountInfo = mountInfo
	}
	// Leave the correct mount alone. Return an error if another filesystem is here.
	if targetMountInfo != nil {
		sameSource := targetMountInfo.Major == sourceMountInfo.Major && targetMountInfo.Minor == sourceMountInfo.Minor && targetMountInfo.Root == "/"
		if network {
			// NFS device numbers can change, so compare the server and export path.
			targetSource, _ := filesystemMountSource(targetMountInfo)
			sameSource = targetSource == mountSource
		}
		if !sameSource || targetMountInfo.FSType != sourceMountInfo.FSType {
			return fmt.Errorf("target %s already mounts a different filesystem or directory", targetPath)
		}
		if supportsProjectQuota(sourceMountInfo.FSType) && !quotaEnabled(targetMountInfo) {
			return fmt.Errorf("target %s is mounted without project quota enforcement", targetPath)
		}
		return nil
	}
	// Before mounting a local device, check that it still matches the saved device number.
	if !network {
		var deviceInfo unix.Stat_t
		if err := system.stat(filepath.Join(hostPath, mountSource), &deviceInfo); err != nil {
			return err
		}
		if !matchesPoolDevice(&deviceInfo, sourceMountInfo) {
			return fmt.Errorf("pool device %s does not match its source mount", sourceMountInfo.Source)
		}
	}
	if err := system.runHost("/usr/bin/mkdir", "-p", "--", targetPath); err != nil {
		return err
	}
	// Keep the existing data and mount settings. Add prjquota only for ext4 and XFS.
	options := quotaMountOptions(sourceMountInfo, supportsProjectQuota(sourceMountInfo.FSType))
	log.Info("Mounting filesystem pool source at node target", "source", mountSource, "targetPath", targetPath, "filesystem", sourceMountInfo.FSType, "options", options)
	return system.runHost("/usr/bin/mount", "-t", sourceMountInfo.FSType, "-o", options, mountSource, targetPath)
}

func mountBlockVolume(sourcePath, targetPath, hostPath string) {
	log.V(3).Info("Checking block pool mount", "targetPath", targetPath, "sourcePath", sourcePath)
	deviceInfos, err := lookupDeviceInfoByVolume(sourcePath)
	if err != nil {
		panic(err)
	}
	if len(deviceInfos) > 1 {
		panic(fmt.Errorf("Multiple device infos found"))
	} else if len(deviceInfos) == 0 {
		log.Info("No device info found")
		panic("No device infos found")
	}
	exit, err := chroot(hostPath)
	if err != nil {
		panic(err)
	}
	defer func() {
		err := exit()
		if err != nil {
			panic(err)
		}
	}()

	devicePath := deviceInfos[0].GetSourceDevice()
	mountIfNotMounted(targetPath, hostPath, devicePath)
}

// prepareBlockDeviceFilesystem detects or creates the filesystem on devicePath
// and prepares ext4 for project quotas before the device is mounted.
func prepareBlockDeviceFilesystem(devicePath string) error {
	// Check if a filesystem already exists on the device.
	out, err := fsTypeCommand(devicePath)
	if err != nil {
		log.Error(err, "unable to determine filesystem type on device", "devicePath", devicePath)
		log.Info("Filesystem type command output", "output", string(out))
	}
	fsType := strings.TrimSpace(string(out))
	if len(out) == 0 {
		log.Info("Creating XFS filesystem on device", "devicePath", devicePath)
		out, err := createXfs(devicePath)
		if err != nil {
			return fmt.Errorf("failed to create XFS filesystem on %s: %w (output: %q)", devicePath, err, out)
		}
		log.Info("Created XFS filesystem", "output", string(out))
		return nil
	}

	switch fsType {
	case "xfs":
		// Existing XFS needs no on-disk preparation; the caller mounts it with prjquota.
		log.Info("Existing XFS filesystem is ready for quota-enabled mount", "devicePath", devicePath)
	case "ext4":
		// Prepare ext4 quota support on the block device before mounting.
		tune2fsPath, err := findCommandPath("tune2fs", func(path string) error {
			_, err := exec.LookPath(path)
			return err
		})
		if err != nil {
			return err
		}
		if err := tune2fsCommand(tune2fsPath, devicePath, runQuotaCommand); err != nil {
			return fmt.Errorf("failed to prepare ext4 for project quotas on %s: %w", devicePath, err)
		}
		log.Info("Prepared ext4 for project quotas", "devicePath", devicePath)
	}
	return nil
}

// performs a bindmount on the host if one is needed
func bindMountPathOnHost(sourceMountInfo *mount.Info, sourceInfo os.FileInfo, targetPath, hostPath string) {
	exit, err := chroot(hostPath)
	if err != nil {
		panic(err)
	}
	defer func() {
		err := exit()
		if err != nil {
			panic(err)
		}
	}()

	// get mounts on the host
	hostMountf, err := os.Open("/proc/1/mountinfo")
	if err != nil {
		log.Error(err, "unable to open host mountinfo")
		os.Exit(1)
	}
	defer hostMountf.Close()

	major, minor := sourceMountInfo.Major, sourceMountInfo.Minor

	// filter out any mounts that aren't associated with the source device
	hostMounts, err := mount.GetMountsFromReader(hostMountf, func(mountInfo *mount.Info) (skip, stop bool) {
		return mountInfo.Major != major || mountInfo.Minor != minor, false
	})
	if err != nil {
		log.Error(err, "unable to read host mountinfo")
		os.Exit(1)
	}

	bindSource, err := selectBindSource(sourceInfo, hostMounts, targetPath, os.Stat)
	if err != nil {
		log.Error(err, "unable to bind mount filesystem", "major", major, "minor", minor)
		os.Exit(1)
	}
	if bindSource == "" {
		return
	}
	if err := prepareMountTarget(targetPath); err != nil {
		panic(err)
	}
	log.Info("Bind mounting", "source", bindSource, "target", targetPath)
	out, err := bindMountCommand(bindSource, targetPath)
	if err != nil {
		log.Error(err, "failed to bind mount")
	}
	log.Info("Output", "out", string(out))
}

// selectBindSource returns the kubelet pod mount of the source directory, or an
// empty path if targetPath already mounts it. Some filesystems, such as NFS,
// report Root="/" for subdirectory mounts, so compare directory identity instead.
func selectBindSource(sourceInfo os.FileInfo, hostMounts []*mount.Info, targetPath string, stat func(string) (os.FileInfo, error)) (string, error) {
	for _, mountInfo := range hostMounts {
		if mountInfo.Mountpoint != targetPath {
			continue
		}
		info, err := stat(targetPath)
		if err != nil {
			return "", fmt.Errorf("unable to check existing mount %s: %w", targetPath, err)
		}
		if !os.SameFile(sourceInfo, info) {
			return "", fmt.Errorf("%s is already mounted from another directory", targetPath)
		}
		return "", nil
	}
	for _, mountInfo := range hostMounts {
		if !strings.HasPrefix(mountInfo.Mountpoint, "/var/lib/kubelet/pods/") {
			continue
		}
		// A mount that cannot be checked, such as a stale consumer volume, is not the source.
		if info, err := stat(mountInfo.Mountpoint); err == nil && os.SameFile(sourceInfo, info) {
			return mountInfo.Mountpoint, nil
		}
	}
	return "", fmt.Errorf("unable to find kubelet pod mount for filesystem")
}

func mountIfNotMounted(targetPath, hostPath, hostMountPath string) {
	// Check if path is already mounted
	chrootInfos, err := lookupFindmntInfoByVolume(targetPath)
	if err != nil {
		log.Error(err, "unable to determine volume info", "path", targetPath)
	}
	if len(chrootInfos) == 0 || chrootInfos[0].GetSourcePath() != hostMountPath {
		log.Info("Found mount info", "source path on host", hostMountPath)
		log.Info("Target path", "path", targetPath)
		log.Info("host path", "path", hostPath)
		_, err := os.Stat(hostMountPath)
		if os.IsNotExist(err) {
			mountInfo, err := findMntBySource(hostMountPath)
			if err != nil {
				panic(err)
			}
			infos, err := parseMntInfoJSON(mountInfo)
			if err != nil {
				panic(err)
			}
			if len(infos) == 0 {
				log.Info("No mount info found for source", "source", hostMountPath)
				os.Exit(1)
			}
			if len(infos) > 1 {
				log.Info("Multiple mount infos found, filtering for global CSI mount", "count", len(infos))
				filtered := filterGlobalMounts(infos)
				if len(filtered) != 1 {
					log.Info("Unable to determine unique global mount", "count", len(filtered))
					os.Exit(1)
				}
				infos = filtered
			}
			log.Info("Found host path by source", "path", infos[0].Target)
			hostMountPath = string(infos[0].Target)
		}
		pathInfo, err := os.Stat(hostMountPath)
		if err != nil {
			panic(err)
		}
		if err := prepareMountTarget(targetPath); err != nil {
			panic(err)
		}

		if pathInfo.IsDir() {
			log.Info("Bind mounting", "path", hostMountPath)
			out, err := bindMountCommand(hostMountPath, targetPath)
			if err != nil {
				log.Error(err, "failed to mount path on host.")
			}
			log.Info("Output", "out", string(out))
		} else if pathInfo.Mode()&os.ModeDevice > 0 {
			log.Info("Mounting device", "path", hostMountPath)
			// Filesystem setup can be destructive or expensive, so only do it
			// when this path is actually about to be mounted.
			if err := prepareBlockDeviceFilesystem(hostMountPath); err != nil {
				panic(err)
			}
			// Block pools enable project quotas explicitly; the command helper adds no defaults.
			out, err := mountDeviceCommandWithFlags(hostMountPath, targetPath, "-o", "prjquota")
			if err != nil {
				log.Error(err, "failed to mount device to path on host.")
			}
			log.Info("Output", "out", string(out))
		}
	}
}

// prepareMountTarget creates directory tree for targetPath if it does not exist.
// if targetPath is found to be a stale mount, it is unmounted so the proper mount can be performed.
func prepareMountTarget(targetPath string) error {
	// MkdirAll returns nil if it can successfully stat targetPath and sees it as a directory
	// however, if the stat fails (due to a broken mount), it will still attempt to call Mkdir which
	// will return an ErrExist error since the directory already exists.
	if err := os.MkdirAll(targetPath, 0750); err != nil {
		if !os.IsExist(err) {
			return err
		}
		log.Info("Unmounting stale mount", "path", targetPath)
		out, umountErr := unmountPathCommand(targetPath)
		if umountErr != nil {
			return fmt.Errorf("failed to unmount stale mount: %w: %s", umountErr, string(out))
		}
	}
	return nil
}

func isBlockDevice(path string) (bool, error) {
	pathInfo, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return pathInfo.Mode()&os.ModeDevice > 0, nil
}

func lookupDeviceInfoByVolume(volumePath string) ([]DeviceInfo, error) {
	deviceInfoJSON, err := lsblkCommand(volumePath)
	if err != nil {
		return make([]DeviceInfo, 0), err
	}
	blockDevices := BlockDevices{}
	if err := json.Unmarshal(deviceInfoJSON, &blockDevices); err != nil {
		return make([]DeviceInfo, 0), err
	}
	return blockDevices.Blockdevices, nil
}

// lookupFindmntInfoByVolume looks up the find mount information based on the path passed in.
func lookupFindmntInfoByVolume(volumePath string) ([]FindmntInfo, error) {
	mntInfoJSON, err := findMntByVolume(volumePath)
	if err != nil {
		return make([]FindmntInfo, 0), err
	}
	return parseMntInfoJSON(mntInfoJSON)
}

func parseMntInfoJSON(mntInfoJSON []byte) ([]FindmntInfo, error) {
	mntinfo := FileSystems{}
	if err := json.Unmarshal(mntInfoJSON, &mntinfo); err != nil {
		return mntinfo.Filesystems, errors.Wrapf(err, "unable to unmarshal [%v]", mntInfoJSON)
	}
	return mntinfo.Filesystems, nil
}

// GetSourcePath returns the source part of the source field. The source field format is /dev/device[/path/on/device]
func (f *FindmntInfo) GetSourcePath() string {
	match := sourceRgx.FindStringSubmatch(f.Source)
	if len(match) != 2 {
		return strings.TrimPrefix(f.Source, rhcosPrefix)
	}
	return strings.TrimPrefix(match[1], rhcosPrefix)
}

// GetOptions returns a split list of all the mount options.
func (f *FindmntInfo) GetOptions() []string {
	return strings.Split(f.Options, ",")
}

// GetSourceDevice returns the path to the device /dev/<device>
func (b *DeviceInfo) GetSourceDevice() string {
	return filepath.Join("/dev", b.Name)
}

// filterGlobalMounts filters mount infos to only include CSI global mounts,
// excluding per-pod bind mounts. This handles storage providers like CephFS
// that create both a global mount and a per-pod bind mount.
func filterGlobalMounts(infos []FindmntInfo) []FindmntInfo {
	var globalMounts []FindmntInfo
	for _, info := range infos {
		if strings.Contains(info.Target, "/globalmount") {
			globalMounts = append(globalMounts, info)
		}
	}
	return globalMounts
}

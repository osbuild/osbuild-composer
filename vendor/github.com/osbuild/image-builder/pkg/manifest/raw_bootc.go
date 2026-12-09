package manifest

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/osbuild/image-builder/internal/common"
	"github.com/osbuild/image-builder/pkg/artifact"
	"github.com/osbuild/image-builder/pkg/container"
	"github.com/osbuild/image-builder/pkg/customizations/fsnode"
	"github.com/osbuild/image-builder/pkg/customizations/users"
	"github.com/osbuild/image-builder/pkg/disk"
	"github.com/osbuild/image-builder/pkg/osbuild"
	"github.com/osbuild/image-builder/pkg/platform"
)

// A RawBootcImage represents a raw bootc image file which can be booted in a
// hypervisor.
type RawBootcImage struct {
	Base

	filename string
	platform platform.Platform

	containers     []container.SourceSpec
	containerSpecs []container.Spec // 0=root container, 1+ are payload containers

	// PayloadContainers are optional container to embed in the image's
	// container storage
	PayloadContainers []container.SourceSpec

	// TargetRef is the container reference recorded for future updates.
	TargetRef string

	// Source pipeline for files written to raw partitions
	SourcePipeline string

	// This is used to copy the container kernel and initramfs into the PXE tar tree
	KernelVersion string

	// This adds directories to the root filesystem so that dmsquash-live will boot it
	LiveBoot bool

	UnifiedKernel bool
	Aboot         bool
	Bootloader    *string

	// customizations go here because there is no intermediate
	// tree, with `bootc install to-filesystem` we can only work
	// with the image itself
	PartitionTable *disk.PartitionTable

	// OSCustomizations to apply to the base OS
	OSCustomizations OSCustomizations

	// DiskCustomizations can influence things in the base OS tree
	DiskCustomizations DiskCustomizations

	inlineData []string
}

func (p RawBootcImage) Filename() string {
	return p.filename
}

func (p *RawBootcImage) SetFilename(filename string) {
	p.filename = filename
}

func (p *RawBootcImage) installPlatform() platform.Platform {
	// Aboot installs do not use bootupd or require the ESP to be mounted at
	// /boot/efi. Bootc discovers and mounts an ESP itself for ukiboot.
	if p.Aboot {
		return &platform.Data{}
	}
	return p.platform
}

func NewRawBootcImage(buildPipeline Build, containers []container.SourceSpec, platform platform.Platform) *RawBootcImage {
	p := &RawBootcImage{
		Base:     NewBase("image", buildPipeline),
		filename: "disk.img",
		platform: platform,

		containers:     containers,
		SourcePipeline: buildPipeline.Name(),
	}
	buildPipeline.addDependent(p)
	return p
}

func (p *RawBootcImage) getContainerSources() []container.SourceSpec {
	var sources []container.SourceSpec

	sources = append(sources, p.containers...)
	return append(sources, p.PayloadContainers...)
}

func (p *RawBootcImage) getContainerSpecs() []container.Spec {
	return p.containerSpecs
}

func (p *RawBootcImage) serializeStart(inputs Inputs) error {
	if len(p.containerSpecs) > 0 {
		return errors.New("RawBootcImage: double call to serializeStart()")
	}
	p.containerSpecs = inputs.Containers
	return nil
}

func (p *RawBootcImage) serializeEnd() {
	if len(p.containerSpecs) == 0 {
		panic("serializeEnd() call when serialization not in progress")
	}
	p.containerSpecs = nil
}

func buildHomedirPaths(users []users.User) []osbuild.MkdirStagePath {
	var containsRootUser, containsNormalUser bool

	for _, user := range users {
		if user.Name == "root" {
			containsRootUser = true
		} else {
			containsNormalUser = true
		}
	}

	rootHomePath := osbuild.MkdirStagePath{
		Path:    "/var/roothome",
		Mode:    common.ToPtr(os.FileMode(0700)),
		ExistOk: true,
	}
	userHomePath := osbuild.MkdirStagePath{
		Path:    "/var/home",
		Mode:    common.ToPtr(os.FileMode(0755)),
		ExistOk: true,
	}
	switch {
	case containsRootUser && containsNormalUser:
		return []osbuild.MkdirStagePath{rootHomePath, userHomePath}
	case containsRootUser:
		return []osbuild.MkdirStagePath{rootHomePath}
	case containsNormalUser:
		return []osbuild.MkdirStagePath{userHomePath}
	default:
		return nil
	}
}

func (p *RawBootcImage) serialize() (osbuild.Pipeline, error) {
	pipeline, err := p.Base.serialize()
	if err != nil {
		return osbuild.Pipeline{}, err
	}

	pt := p.PartitionTable
	if pt == nil {
		return osbuild.Pipeline{}, fmt.Errorf("no partition table in live image")
	}

	for _, stage := range osbuild.GenImagePrepareStages(pt, p.filename, osbuild.PTSfdisk, p.SourcePipeline) {
		pipeline.AddStage(stage)
	}

	// Label the root and /boot mount points before bootc install so that
	// all files in the ostree repository and /boot hierarchy are properly
	// labeled. Without this, the mount point directories end up as
	// unlabeled_t and every file written by bootc inherits that label.
	// See https://github.com/coreos/fedora-coreos-tracker/issues/1771
	// and https://github.com/coreos/fedora-coreos-tracker/issues/1772
	if p.OSCustomizations.SELinux != "" {
		selinuxStages, err := p.genMountpointSELinuxStages()
		if err != nil {
			return osbuild.Pipeline{}, err
		}
		for _, stage := range selinuxStages {
			pipeline.AddStage(stage)
		}
	}

	if len(p.containerSpecs) != 1+len(p.PayloadContainers) {
		return osbuild.Pipeline{}, fmt.Errorf("expected %d container(s) but got %v", 1+len(p.PayloadContainers), p.containerSpecs)
	}
	opts := &osbuild.BootcInstallToFilesystemOptions{}
	// Unified kernels cannot have custom kernel options
	if !p.UnifiedKernel && !p.Aboot {
		opts.Kargs = p.OSCustomizations.KernelOptionsAppend
	}
	// Unified implies that the composefs backend must be used
	if p.UnifiedKernel || p.Aboot {
		opts.ComposeFS = common.ToPtr(true)
	}
	if p.Bootloader != nil {
		opts.Bootloader = *p.Bootloader
	}
	if p.TargetRef != "" {
		opts.TargetImgref = p.TargetRef
	} else if len(p.containers) > 0 {
		opts.TargetImgref = p.containers[0].Name
	}
	inputs := osbuild.ContainerDeployInputs{
		Images: osbuild.NewContainersInputForSingleSource(p.containerSpecs[0]),
	}
	installPlatform := p.installPlatform()
	devices, mounts, err := osbuild.GenBootupdDevicesMounts(p.filename, p.PartitionTable, installPlatform)
	if err != nil {
		return osbuild.Pipeline{}, err
	}
	st, err := osbuild.NewBootcInstallToFilesystemStage(opts, inputs, devices, mounts, installPlatform)
	if err != nil {
		return osbuild.Pipeline{}, err
	}
	pipeline.AddStage(st)

	for _, stage := range osbuild.GenImageFinishStages(pt, p.filename) {
		pipeline.AddStage(stage)
	}

	if !p.UnifiedKernel && !p.Aboot {
		// all our customizations work directly on the mounted deployment
		// root from the image so generate the devices/mounts for all
		devices, mounts, err = osbuild.GenBootupdDevicesMounts(p.filename, p.PartitionTable, p.platform)
		if err != nil {
			return osbuild.Pipeline{}, fmt.Errorf("gen devices stage failed %w", err)
		}

		mounts = append(mounts, *osbuild.NewOSTreeDeploymentMountDefault("ostree.deployment", osbuild.OSTreeMountSourceMount))
		mounts = append(mounts, *osbuild.NewBindMount("bind-ostree-deployment-to-tree", "mount://", "tree://"))

		// Install the container payloads into the default container storage
		// The first entry in containerSpecs is the image's root container, any additional ones
		// are payloads
		if len(p.containerSpecs) > 1 {
			for _, stage := range osbuild.GenContainerStorageStagesWithMounts("", p.containerSpecs[1:], devices, mounts) {
				pipeline.AddStage(stage)
			}
		}

		postStages := []*osbuild.Stage{}

		fsCfgStages, err := filesystemConfigStages(pt, p.DiskCustomizations.MountConfiguration)
		if err != nil {
			return osbuild.Pipeline{}, err
		}
		for _, stage := range fsCfgStages {
			stage.Mounts = mounts
			stage.Devices = devices
			postStages = append(postStages, stage)
		}

		// customize the image
		if len(p.OSCustomizations.Groups) > 0 {
			groupsStage := osbuild.GenGroupsStage(p.OSCustomizations.Groups)
			groupsStage.Mounts = mounts
			groupsStage.Devices = devices
			postStages = append(postStages, groupsStage)
		}

		if len(p.OSCustomizations.Users) > 0 {
			// ensure home root dir (currently /var/home, /var/roothome) is
			// available
			mkdirStage := osbuild.NewMkdirStage(&osbuild.MkdirStageOptions{
				Paths: buildHomedirPaths(p.OSCustomizations.Users),
			})
			mkdirStage.Mounts = mounts
			mkdirStage.Devices = devices
			postStages = append(postStages, mkdirStage)

			// add the users
			usersStage, err := osbuild.GenUsersStage(p.OSCustomizations.Users, false)
			if err != nil {
				return osbuild.Pipeline{}, fmt.Errorf("user stage failed %w", err)
			}
			usersStage.Mounts = mounts
			usersStage.Devices = devices
			postStages = append(postStages, usersStage)
		}

		if p.LiveBoot {
			// The dracut dmsquash-live module has a check for the root filesystem
			// This is a kludge to work around this: On Fedora and RHEL10 it expects /usr in the root
			// of the filesystem, and on RHEL9 it expects /proc
			// dracut version 110 and later also checks for /ostree but we cannot depend on that
			// version being available everywhere.
			var dirNodes []*fsnode.Directory
			for _, path := range []string{"/usr", "/proc"} {
				d, err := fsnode.NewDirectory(path, common.ToPtr(os.FileMode(0755)), nil, nil, false)
				if err != nil {
					return osbuild.Pipeline{}, fmt.Errorf("directory failed %w", err)
				}
				dirNodes = append(dirNodes, d)
			}
			stages := osbuild.GenDirectoryNodesStages(dirNodes)

			// NOTE this filters out the deployment mount, the /usr and /proc directories
			// need to be in the root of the ostree filesystem, not in the deployment
			var noDeploymentMounts []osbuild.Mount
			for _, m := range mounts {
				if m.Type == "org.osbuild.ostree.deployment" {
					continue
				}
				noDeploymentMounts = append(noDeploymentMounts, m)
			}
			for _, stage := range stages {
				stage.Mounts = noDeploymentMounts
				stage.Devices = devices
			}
			postStages = append(postStages, stages...)
		}

		if p.OSCustomizations.Subscription != nil {
			subStage, subDirs, subFiles, subServices, err := subscriptionService(
				*p.OSCustomizations.Subscription,
				&subscriptionServiceOptions{
					// ostree based: unit in /etc (not /usr commit content),
					// insights on boot
					InsightsOnBoot: true,
					UnitPath:       osbuild.EtcUnitPath,
					// no-op for now: manifestForDisk never sets OSCustomizations.PermissiveRHC
					PermissiveRHC: common.ValueOrEmpty(p.OSCustomizations.PermissiveRHC),
				})
			if err != nil {
				return osbuild.Pipeline{}, err
			}

			subFileStages, err := p.genFileStagesAndRecordInlineData(subFiles)
			if err != nil {
				return osbuild.Pipeline{}, err
			}
			stages := []*osbuild.Stage{subStage}
			stages = append(stages, osbuild.GenDirectoryNodesStages(subDirs)...)
			stages = append(stages, subFileStages...)
			stages = append(stages, osbuild.NewSystemdStage(&osbuild.SystemdStageOptions{
				EnabledServices: subServices,
			}))
			for _, stage := range stages {
				stage.Mounts = mounts
				stage.Devices = devices
			}
			postStages = append(postStages, stages...)
		}

		// First create custom directories, because some of the custom files may depend on them
		if len(p.OSCustomizations.Directories) > 0 {

			stages := osbuild.GenDirectoryNodesStages(p.OSCustomizations.Directories)
			for _, stage := range stages {
				stage.Mounts = mounts
				stage.Devices = devices
			}
			postStages = append(postStages, stages...)
		}

		if len(p.OSCustomizations.Files) > 0 {
			stages, err := p.genFileStagesAndRecordInlineData(p.OSCustomizations.Files)
			if err != nil {
				return osbuild.Pipeline{}, err
			}
			for _, stage := range stages {
				stage.Mounts = mounts
				stage.Devices = devices
			}
			postStages = append(postStages, stages...)
		}

		for _, stage := range osbuild.GenSymlinkNodesStages(p.OSCustomizations.Symlinks) {
			stage.Mounts = mounts
			stage.Devices = devices
			postStages = append(postStages, stage)
		}

		// The ignition stamp must be created after bootc install, otherwise bootc will error out
		// because the boot partition is not empty.
		// That's why we have to pass `mount://boot/` and can't write to `tree://boot/`.
		if p.OSCustomizations.Ignition != nil {
			var ignitionStage *osbuild.Stage
			if len(p.OSCustomizations.Ignition.ProvisioningURL) > 0 {
				urls := strings.Fields(p.OSCustomizations.Ignition.ProvisioningURL)
				opts := osbuild.IgnitionStageOptions{
					Network: urls,
					Target:  "mount://boot/",
				}
				ignitionStage = osbuild.NewIgnitionStage(&opts)
			} else if p.OSCustomizations.Ignition.Empty {
				opts := osbuild.IgnitionStageOptions{
					Target: "mount://boot/",
				}
				ignitionStage = osbuild.NewIgnitionStage(&opts)
			}
			var err error
			// We cannot reuse the existing mounts because the generated ostree mounts are shadowing /boot and the file ends up
			// in the wrong place. We reuse the bootupd mount generator as it's enough for this. We just need /boot.
			ignitionStage.Devices, ignitionStage.Mounts, err = osbuild.GenBootupdDevicesMounts(p.filename, p.PartitionTable, p.platform)
			if err != nil {
				return osbuild.Pipeline{}, fmt.Errorf("gen devices stage failed %w", err)
			}
			postStages = append(postStages, ignitionStage)
		}

		// Apply grub2 console configuration (terminal_input, terminal_output,
		// serial) via the grub2.d stage which writes a drop-in config file
		// under boot/grub2/. Like ignition, this writes to /boot so we use
		// bootupd mounts.
		if grub2dCfg := osbuild.NewGrub2DConfigFromGrub2Config(p.OSCustomizations.Grub2Config); grub2dCfg != nil {
			grub2dOpts := &osbuild.Grub2DStageOptions{
				Config: grub2dCfg,
				Path:   "mount://boot/grub2/console.cfg",
			}
			grub2dStage := osbuild.NewGrub2DStage(grub2dOpts)
			grub2dStage.Devices, grub2dStage.Mounts, err = osbuild.GenBootupdDevicesMounts(p.filename, p.PartitionTable, p.platform)
			if err != nil {
				return osbuild.Pipeline{}, fmt.Errorf("gen devices for grub2.d stage failed %w", err)
			}
			postStages = append(postStages, grub2dStage)
		}

		pipeline.AddStages(postStages...)

		// In case we created any files in the deploy directory we need to relabel
		// then per the selinux policy
		if p.OSCustomizations.SELinux != "" {
			if len(postStages) > 0 {
				for _, changedFile := range []string{"/etc", "/var"} {
					opts := &osbuild.SELinuxStageOptions{
						Target:       "tree://" + changedFile,
						FileContexts: fmt.Sprintf("etc/selinux/%s/contexts/files/file_contexts", p.OSCustomizations.SELinux),
						ExcludePaths: []string{"/sysroot"},
					}
					selinuxStage := osbuild.NewSELinuxStage(opts)
					selinuxStage.Mounts = mounts
					selinuxStage.Devices = devices
					pipeline.AddStage(selinuxStage)
				}
			}
		}
	}

	return pipeline, nil
}

// genMountpointSELinuxStages creates stages that label the root and /boot
// mount point directories with proper SELinux contexts before bootc install.
//
// Without this, the mount point directories on the freshly created
// filesystems are unlabeled (unlabeled_t) and bootc install inherits
// that label for all files it writes.
//
// The approach mirrors what COSA does:
//  1. Create /boot (and /boot/efi on UEFI) directories on the root filesystem
//  2. Label the root mount (without /boot mounted) so the /boot directory
//     mountpoint itself gets the correct label
//  3. Label /boot (with /boot mounted) so /boot/efi gets labeled correctly
//
// The file_contexts used for labeling come from the source pipeline (the
// extracted container tree) via an input reference.
func (p *RawBootcImage) genMountpointSELinuxStages() ([]*osbuild.Stage, error) {
	stages := make([]*osbuild.Stage, 0, 3)

	devices, allMounts, err := osbuild.GenBootupdDevicesMounts(p.filename, p.PartitionTable, p.installPlatform())
	if err != nil {
		return nil, fmt.Errorf("generating devices/mounts for mountpoint SELinux labeling: %w", err)
	}

	// Partition mounts by target for selective mounting.
	// Note: rootAndBootMounts intentionally excludes the EFI mount - we only
	// need to mount /boot to create and label the /boot/efi directory, the
	// EFI partition itself is not mounted during pre-install labeling.
	var rootMounts []osbuild.Mount
	var rootAndBootMounts []osbuild.Mount
	hasBootPartition := false
	hasEFIPartition := false
	for _, mnt := range allMounts {
		switch mnt.Target {
		case "/":
			rootMounts = append(rootMounts, mnt)
			rootAndBootMounts = append(rootAndBootMounts, mnt)
		case "/boot":
			hasBootPartition = true
			rootAndBootMounts = append(rootAndBootMounts, mnt)
		case "/boot/efi":
			hasEFIPartition = true
		}
	}

	// 1a. Create /boot directory on root filesystem (only root mounted,
	//     so /boot is just a directory on the root fs, not a mount point)
	if hasBootPartition || hasEFIPartition {
		mkdirBootStage := osbuild.NewMkdirStage(&osbuild.MkdirStageOptions{
			Paths: []osbuild.MkdirStagePath{
				{
					Path: "mount://-/boot",
					Mode: common.ToPtr(os.FileMode(0755)),
				},
			},
		})
		mkdirBootStage.Devices = devices
		mkdirBootStage.Mounts = rootMounts
		stages = append(stages, mkdirBootStage)
	}

	// 1b. Create /boot/efi directory on the boot filesystem (needs both
	//     root and boot mounted so the boot partition is accessible)
	if hasEFIPartition && hasBootPartition {
		mkdirEfiStage := osbuild.NewMkdirStage(&osbuild.MkdirStageOptions{
			Paths: []osbuild.MkdirStagePath{
				{
					Path: "mount://boot/efi",
					Mode: common.ToPtr(os.FileMode(0755)),
				},
			},
		})
		mkdirEfiStage.Devices = devices
		mkdirEfiStage.Mounts = rootAndBootMounts
		stages = append(stages, mkdirEfiStage)
	}

	// Tree input for file_contexts from the source pipeline
	fileContextsInputName := "tree"
	fileContextsInput := osbuild.NewPipelineTreeInputs(fileContextsInputName, p.SourcePipeline)
	fileContextsPath := fmt.Sprintf("input://%s/etc/selinux/%s/contexts/files/file_contexts",
		fileContextsInputName, p.OSCustomizations.SELinux)

	// 2. Label root mount point (without /boot mounted so that the
	//    /boot directory mountpoint gets labeled)
	rootSELinuxStage := osbuild.NewSELinuxStage(&osbuild.SELinuxStageOptions{
		FileContexts: fileContextsPath,
		Target:       "mount://-/",
	})
	rootSELinuxStage.Devices = devices
	rootSELinuxStage.Mounts = rootMounts
	rootSELinuxStage.Inputs = fileContextsInput
	stages = append(stages, rootSELinuxStage)

	// 3. Label /boot mount point (with /boot mounted so that /boot/efi
	//    gets labeled)
	if hasBootPartition {
		bootSELinuxStage := osbuild.NewSELinuxStage(&osbuild.SELinuxStageOptions{
			FileContexts: fileContextsPath,
			Target:       "mount://-/boot/",
		})
		bootSELinuxStage.Devices = devices
		bootSELinuxStage.Mounts = rootAndBootMounts
		bootSELinuxStage.Inputs = fileContextsInput
		stages = append(stages, bootSELinuxStage)
	}

	return stages, nil
}
func (p *RawBootcImage) getInline() []string {
	return p.inlineData
}

// genFileStagesAndRecordInlineData returns the stages that create the given
// files and records their content as inline data for getInline().
func (p *RawBootcImage) genFileStagesAndRecordInlineData(files []*fsnode.File) ([]*osbuild.Stage, error) {
	for _, file := range files {
		// files that come via an URI are not inline data, they
		// would need to be added to the manifest sources via a
		// fileRefs() implementation like the one in the OS pipeline
		if file.URI() != "" {
			return nil, fmt.Errorf("cannot create file %q from %q: files from an URI are not supported for bootc disk images", file.Path(), file.URI())
		}
		p.inlineData = append(p.inlineData, string(file.Data()))
	}

	return osbuild.GenFileNodesStages(files), nil
}

// XXX: copied from raw.go
func (p *RawBootcImage) Export() *artifact.Artifact {
	p.Base.export = true
	return artifact.New(p.Name(), p.Filename(), nil)
}

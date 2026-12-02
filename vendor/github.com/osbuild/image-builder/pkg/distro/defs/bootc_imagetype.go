package defs

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"

	"github.com/osbuild/blueprint/pkg/blueprint"
	"github.com/osbuild/image-builder/internal/common"
	"github.com/osbuild/image-builder/pkg/arch"
	"github.com/osbuild/image-builder/pkg/bib/osinfo"
	bootccontainer "github.com/osbuild/image-builder/pkg/bootc"
	"github.com/osbuild/image-builder/pkg/container"
	"github.com/osbuild/image-builder/pkg/customizations/anaconda"
	"github.com/osbuild/image-builder/pkg/customizations/ignition"
	"github.com/osbuild/image-builder/pkg/customizations/kickstart"
	"github.com/osbuild/image-builder/pkg/customizations/users"
	"github.com/osbuild/image-builder/pkg/datasizes"
	"github.com/osbuild/image-builder/pkg/disk"
	"github.com/osbuild/image-builder/pkg/disk/partition"
	"github.com/osbuild/image-builder/pkg/distro"
	"github.com/osbuild/image-builder/pkg/distro/bootc"
	"github.com/osbuild/image-builder/pkg/image"
	"github.com/osbuild/image-builder/pkg/manifest"
	"github.com/osbuild/image-builder/pkg/osbuild"
	"github.com/osbuild/image-builder/pkg/pathpolicy"
	"github.com/osbuild/image-builder/pkg/platform"
	"github.com/osbuild/image-builder/pkg/policies"
	"github.com/osbuild/image-builder/pkg/rpmmd"
	"github.com/osbuild/image-builder/pkg/runner"
)

var _ = distro.ImageType(&bootcImageType{})

type bootcImageType struct {
	ImageTypeYAML

	arch     *architecture
	isoLabel string
}

func (t *bootcImageType) Name() string {
	return t.ImageTypeYAML.Name()
}

func (t *bootcImageType) Aliases() []string {
	return t.ImageTypeYAML.NameAliases
}

func (t *bootcImageType) Arch() distro.Arch {
	return t.arch
}

func (t *bootcImageType) Filename() string {
	return t.ImageTypeYAML.Filename
}

func (t *bootcImageType) MIMEType() string {
	return t.ImageTypeYAML.MimeType
}

func (t *bootcImageType) OSTreeRef() string {
	return ""
}

func (t *bootcImageType) ISOLabel() (string, error) {
	return t.isoLabel, nil
}

func (t *bootcImageType) Size(size uint64) uint64 {
	if size == 0 {
		size = 1073741824
	}
	return size
}

func (t *bootcImageType) PartitionType() disk.PartitionTableType {
	// XXX: duplicated from generic/imagetype.go
	basePartitionTable, err := t.BasePartitionTable()
	if errors.Is(err, ErrNoPartitionTableForImgType) {
		return disk.PT_NONE
	}
	if err != nil {
		panic(err)
	}

	return basePartitionTable.Type
}

func (t *bootcImageType) BasePartitionTable() (*disk.PartitionTable, error) {
	bd := t.arch.distro.(*BootcDistro)
	return t.ImageTypeYAML.PartitionTable(bd.id, t.arch.arch.String())
}

func (t *bootcImageType) BootMode() platform.BootMode {
	bd := t.arch.distro.(*BootcDistro)
	// Android aboot is firmware-managed, including on aarch64. The inspect
	// API reports both Android and EFI aboot payloads as unified kernels.
	if bd.containerType == bootccontainer.ContainerTypeAboot {
		return platform.BOOT_NONE
	}

	// Other aarch64 and riscv64 images use UEFI.
	if t.arch.arch == arch.ARCH_AARCH64 || t.arch.arch == arch.ARCH_RISCV64 {
		return platform.BOOT_UEFI
	}

	// UKIs and EFI aboot payloads boot through UEFI without bootupd,
	// so they do not need a BIOSBOOT partition.
	if bd.unifiedKernel || bd.containerType.IsAbootEFI() {
		return platform.BOOT_UEFI
	}

	return platform.BOOT_HYBRID
}

func (t *bootcImageType) PayloadPackageSets() []string {
	return nil
}

func (t *bootcImageType) Exports() []string {
	return t.ImageTypeYAML.Exports
}

func (t *bootcImageType) Extras() []string {
	var names []string
	for _, sp := range t.ImageTypeYAML.Partitions() {
		names = append(names, "partition:"+sp.Name)
	}
	return names
}

func (t *bootcImageType) ExportsWithExtras(refs []string) ([]string, map[string]distro.ExtraRef, error) {
	exports := slices.Clone(t.ImageTypeYAML.Exports)
	extraRefs := make(map[string]distro.ExtraRef)
	partitions := t.ImageTypeYAML.Partitions()
	for _, ref := range refs {
		typ, name, ok := strings.Cut(ref, ":")
		if !ok {
			return nil, nil, fmt.Errorf("invalid extra reference %q, expected type:name (e.g. partition:boot)", ref)
		}
		switch typ {
		case "partition":
			var found bool
			for _, sp := range partitions {
				if sp.Name == name {
					er := distro.ExtraRef{Type: typ, Name: name}
					for _, p := range sp.ExportPipelineNames() {
						extraRefs[p] = er
					}
					exports = append(exports, sp.ExportPipelineNames()...)
					found = true
					break
				}
			}
			if !found {
				return nil, nil, fmt.Errorf("unknown extra %q", ref)
			}
		default:
			return nil, nil, fmt.Errorf("unsupported extra type %q for bootc images", typ)
		}
	}
	return exports, extraRefs, nil
}

func (t *bootcImageType) SupportedBlueprintOptions() []string {
	// The blueprint contains a few fields that are essentially metadata and
	// not configuration / customizations. These should always be implicitly
	// supported by all image types.
	bd := t.arch.distro.(*BootcDistro)
	if bd.containerType.IsAboot() && t.Image == "bootc_disk" {
		return []string{"name", "version", "description"}
	}
	if bd.unifiedKernel && t.Image == "bootc_disk" {
		return []string{"customizations.disk", "name", "version", "description"}
	}
	return append(t.ImageTypeYAML.Blueprint.SupportedOptions, "name", "version", "description")
}

func (t *bootcImageType) RequiredBlueprintOptions() []string {
	return nil
}

func (t *bootcImageType) getDefaultISOConfig() *distro.ISOConfig {
	d := t.Arch().Distro()
	return t.ISOConfig(d.ID(), t.arch.arch.String())
}

// keep in sync with "generic/imagetype.go:checkOptions()"
func (t *bootcImageType) checkOptions(bp *blueprint.Blueprint) ([]string, error) {
	if bp == nil {
		return nil, nil
	}

	if err := distro.ValidateConfig(t, *bp); err != nil {
		errPrefix := fmt.Sprintf("blueprint validation failed for image type %q", t.Name())
		// NOTE (validation-warnings): appending to warnings now, because this
		// is breaking a lot of things the service
		errAsWarning := fmt.Errorf("%s: %w", errPrefix, err)
		return []string{errAsWarning.Error()}, nil
	}

	if err := validateInstallerKickstartContentsConflicts(bp.Customizations); err != nil {
		return nil, fmt.Errorf("blueprint validation failed for image type %q: %w", t.Name(), err)
	}
	return nil, nil
}

func (t *bootcImageType) Manifest(bp *blueprint.Blueprint, options distro.ImageOptions, repos []rpmmd.RepoConfig, seedp *int64) (*manifest.Manifest, []string, error) {
	validationWarnings, err := t.checkOptions(bp)
	if err != nil {
		return nil, nil, err
	}

	mani, manifestWarnings, err := t.manifestWithoutValidation(bp, options, seedp)
	return mani, append(validationWarnings, manifestWarnings...), err
}

func (t *bootcImageType) manifestWithoutValidation(bp *blueprint.Blueprint, options distro.ImageOptions, seedp *int64) (*manifest.Manifest, []string, error) {
	if t.Image != "bootc_disk" && options.Bootc != nil && options.Bootc.TargetRef != "" {
		return nil, nil, fmt.Errorf("bootc target ref is not supported for image type %q", t.Name())
	}

	seed := distro.SeedFrom(seedp)
	//nolint:gosec
	rng := rand.New(rand.NewSource(seed))

	switch t.Image {
	case "bootc_legacy_iso":
		return t.manifestForLegacyISO(bp, options, rng)
	case "bootc_iso":
		return t.manifestForISO(bp, options, rng)
	case "bootc_generic_iso":
		return t.manifestForGenericISO(options, rng)
	case "bootc_ostree_iso":
		return t.manifestForBootcISO(bp, options, rng)
	case "bootc_disk":
		return t.manifestForDisk(bp, options, rng)
	case "pxe_tar":
		return t.manifestForPXETar(bp, options, rng)
	default:
		err := fmt.Errorf("unknown image func: %v for %v", t.Image, t.Name())
		panic(err)
	}
}

func (t *bootcImageType) useLocalStorage(options distro.ImageOptions) bool {
	if options.Bootc != nil {
		return !options.Bootc.UseRemoteContainerSource
	}
	return true
}

func (t *bootcImageType) manifestForDisk(bp *blueprint.Blueprint, options distro.ImageOptions, rng *rand.Rand) (*manifest.Manifest, []string, error) {
	bd := t.arch.distro.(*BootcDistro)
	if bd.imgref == "" {
		return nil, nil, fmt.Errorf("internal error: no base image defined")
	}
	local := t.useLocalStorage(options)
	containerSource := container.SourceSpec{
		Source: bd.imgref,
		Name:   bd.imgref,
		Local:  local,
	}
	buildContainerSource := container.SourceSpec{
		Source: bd.buildImgref,
		Name:   bd.buildImgref,
		Local:  local,
	}

	var customizations *blueprint.Customizations
	if bp != nil {
		customizations = bp.Customizations
	}

	platform := PlatformFor(t.arch.Name(), bd.sourceInfo.UEFIVendor)
	// For the bootc-disk image, the filename is the basename and
	// the extension is added automatically for each disk format
	filename := strings.Split(t.Filename(), ".")[0]

	img := image.NewBootcDiskImage(platform, filename, containerSource, buildContainerSource)
	if options.Bootc != nil {
		img.TargetRef = options.Bootc.TargetRef
	}
	if opts := buildOptions(t); opts != nil {
		img.BuildOptions = opts
	}

	img.Bootloader = bd.bootloader
	img.UnifiedKernel = bd.unifiedKernel
	img.Aboot = bd.containerType.IsAboot()

	img.OSCustomizations.Subscription = options.Subscription
	img.OSCustomizations.Users = users.UsersFromBP(customizations.GetUsers())

	groups, err := customizations.GetGroups()
	if err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Groups = users.GroupsFromBP(groups)
	img.OSCustomizations.SELinux = bd.sourceInfo.SELinuxPolicy
	img.OSCustomizations.BuildSELinux = img.OSCustomizations.SELinux
	if bd.buildSourceInfo != nil {
		img.OSCustomizations.BuildSELinux = bd.buildSourceInfo.SELinuxPolicy
	}
	if bd.sourceInfo != nil && bd.sourceInfo.MountConfiguration != nil {
		img.DiskCustomizations.MountConfiguration = *bd.sourceInfo.MountConfiguration
	}

	imageConfig, err := expandKernelOptions(t.ImageTypeYAML.ImageConfig(bd.id, t.arch.Name()), bd.id, t.arch.Name())
	if err != nil {
		return nil, nil, err
	}
	if imageConfig != nil {
		img.OSCustomizations.KernelOptionsAppend = imageConfig.KernelOptions
	}

	// when we omit default kernel options reset them to be empty
	if options.Bootc != nil && options.Bootc.OmitDefaultKernelArgs {
		img.OSCustomizations.KernelOptionsAppend = []string{}
	}

	if kopts := customizations.GetKernel(); kopts != nil && kopts.Append != "" {
		img.OSCustomizations.KernelOptionsAppend = append(img.OSCustomizations.KernelOptionsAppend, kopts.Append)
	}

	if bl := customizations.GetBootloader(); bl != nil && bl.Grub2 != nil {
		grub2Cfg := &osbuild.GRUB2Config{}
		if len(bl.Grub2.TerminalInput) > 0 {
			grub2Cfg.TerminalInput = bl.Grub2.TerminalInput
		}
		if len(bl.Grub2.TerminalOutput) > 0 {
			grub2Cfg.TerminalOutput = bl.Grub2.TerminalOutput
		}
		if bl.Grub2.Serial != nil {
			grub2Cfg.Serial = *bl.Grub2.Serial
		}
		img.OSCustomizations.Grub2Config = grub2Cfg
	}

	rootfsMinSize := max(bd.rootfsMinSize, options.Size)

	pt, err := t.genPartitionTable(customizations, rootfsMinSize, rng)
	if err != nil {
		return nil, nil, err
	}
	img.PartitionTable = pt

	// Check Directory/File Customizations are valid
	dc := customizations.GetDirectories()
	fc := customizations.GetFiles()
	if err := blueprint.ValidateDirFileCustomizations(dc, fc); err != nil {
		return nil, nil, err
	}
	if err := blueprint.CheckDirectoryCustomizationsPolicy(dc, policies.OstreeCustomDirectoriesPolicies); err != nil {
		return nil, nil, err
	}
	if err := blueprint.CheckFileCustomizationsPolicy(fc, policies.OstreeCustomFilesPolicies); err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Files, err = blueprint.FileCustomizationsToFsNodeFiles(fc)
	if err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Directories, err = blueprint.DirectoryCustomizationsToFsNodeDirectories(dc)
	if err != nil {
		return nil, nil, err
	}

	bpIgnitionCustomization, err := customizations.GetIgnition()
	if err != nil {
		return nil, nil, err
	}
	if bpIgnitionCustomization != nil {
		if bpIgnitionCustomization.FirstBoot != nil {
			img.OSCustomizations.Ignition = ignition.FirstbootOptionsFromBP(*bpIgnitionCustomization.FirstBoot)
		}
	}

	for _, sp := range t.ImageTypeYAML.Partitions() {
		// every partition extra is part of the manifest, so fail early and
		// clearly instead of in the pipeline serialization
		if bd.unifiedKernel && pt.FindPartitionForMountpoint(sp.Mountpoint) == nil {
			return nil, nil, fmt.Errorf("partition extra %q needs a partition for %q, which the default partition table for bootc containers with a unified kernel (UKI) doesn't have: the UKI is installed into the ESP", sp.Name, sp.Mountpoint)
		}
		img.Partitions = append(img.Partitions, image.PartitionConfig{
			Name:        sp.Name,
			Mountpoint:  sp.Mountpoint,
			Filename:    sp.Filename,
			Compression: sp.Compression,
		})
	}

	mf := manifest.New()
	mf.Distro = manifest.DISTRO_FEDORA
	runner := &runner.Linux{}

	if err := img.InstantiateManifestFromContainers(&mf, []container.SourceSpec{containerSource}, runner, rng); err != nil {
		return nil, nil, err
	}

	return &mf, nil, nil
}

func (t *bootcImageType) initAnacondaInstallerBaseFromSourceInfo(img *image.AnacondaInstallerBase, sourceInfo *osinfo.Info, customizations *blueprint.Customizations) error {
	img.RootfsCompression = "zstd"

	if t.arch.Name() == arch.ARCH_X86_64.String() {
		img.ISOCustomizations.BootType = manifest.Grub2ISOBoot
	}

	img.InstallerCustomizations.Product = sourceInfo.OSRelease.Name
	img.InstallerCustomizations.OSVersion = sourceInfo.OSRelease.VersionID
	img.ISOCustomizations.Label = bootc.LabelForISO(&sourceInfo.OSRelease, t.arch.Name())

	img.InstallerCustomizations.FIPS = customizations.GetFIPS()
	var err error
	img.Kickstart, err = kickstart.New(customizations)
	if err != nil {
		return err
	}
	img.Kickstart.Path = osbuild.KickstartPathOSBuild
	if kopts := customizations.GetKernel(); kopts != nil && kopts.Append != "" {
		img.Kickstart.KernelOptionsAppend = append(img.Kickstart.KernelOptionsAppend, kopts.Append)
	}
	img.Kickstart.NetworkOnBoot = true

	instCust, err := customizations.GetInstaller()
	if err != nil {
		return err
	}
	if instCust != nil {
		if instCust.Modules != nil {
			img.InstallerCustomizations.EnabledAnacondaModules = append(img.InstallerCustomizations.EnabledAnacondaModules, instCust.Modules.Enable...)
			img.InstallerCustomizations.DisabledAnacondaModules = append(img.InstallerCustomizations.DisabledAnacondaModules, instCust.Modules.Disable...)
		}
		if instCust.Bootloader != nil && instCust.Bootloader.Grub2 != nil {
			img.InstallerCustomizations.MenuTimeout = instCust.Bootloader.Grub2.MenuTimeout
		}
	}
	img.InstallerCustomizations.EnabledAnacondaModules = append(img.InstallerCustomizations.EnabledAnacondaModules,
		anaconda.ModuleUsers,
		anaconda.ModuleServices,
		anaconda.ModuleSecurity,
		// XXX: get from the imagedefs
		anaconda.ModuleNetwork,
		anaconda.ModulePayloads,
		anaconda.ModuleRuntime,
		anaconda.ModuleStorage,
	)
	if bpKernel := customizations.GetKernel(); bpKernel.Append != "" {
		img.InstallerCustomizations.KernelOptionsAppend = append(img.InstallerCustomizations.KernelOptionsAppend, bpKernel.Append)
	}

	img.Kickstart.OSTree = &kickstart.OSTree{
		OSName: "default",
	}

	// see https://github.com/osbuild/bootc-image-builder/issues/733
	img.ISOCustomizations.RootfsType = manifest.SquashfsRootfs
	img.ISOCustomizations.RootfsExcludes = []string{
		"boot/efi/.*",
		"boot/grub2/.*",
		"boot/config-.*",
		"boot/initramfs-.*",
		"boot/loader/.*",
		"boot/symvers-.*",
		"boot/System.map-.*",
		"usr/lib/sysimage/rpm/.*",
		"var/lib/rpm/.*",
		"var/lib/yum/.*",
		"var/lib/dnf/.*",
	}

	// Enabled by default to keep backwards compatibility
	img.InstallerCustomizations.InstallWeakDeps = true

	return nil
}

func (t *bootcImageType) manifestForISO(bp *blueprint.Blueprint, options distro.ImageOptions, rng *rand.Rand) (*manifest.Manifest, []string, error) {
	bd := t.arch.distro.(*BootcDistro)
	if bd.imgref == "" {
		return nil, nil, fmt.Errorf("internal error in bootc iso: no base image defined")
	}
	if options.Bootc == nil || options.Bootc.InstallerPayloadRef == "" {
		return nil, nil, fmt.Errorf("no installer payload bootc ref set")
	}
	payloadRef := options.Bootc.InstallerPayloadRef
	local := t.useLocalStorage(options)
	imgref := bd.imgref
	containerSource := container.SourceSpec{
		Source: imgref,
		Name:   imgref,
		Local:  local,
	}
	sourceInfo := bd.sourceInfo
	// XXX: keep it simple for now, we may allow this in the future
	if bd.buildImgref != bd.imgref {
		return nil, nil, fmt.Errorf("cannot use build-containers with anaconda installer images")
	}

	var customizations *blueprint.Customizations
	if bp != nil {
		customizations = bp.Customizations
	}

	platformi := PlatformFor(t.arch.Name(), sourceInfo.UEFIVendor)
	platformi.ImageFormat = platform.FORMAT_ISO

	img := image.NewAnacondaContainerInstaller(platformi, t.Filename(), containerSource)
	if err := t.initAnacondaInstallerBaseFromSourceInfo(&img.AnacondaInstallerBase, sourceInfo, customizations); err != nil {
		return nil, nil, err
	}
	if opts := buildOptions(t); opts != nil {
		img.BuildOptions = opts
	}
	img.ContainerRemoveSignatures = true
	// we auto-detect the lorax config from the source info
	img.InstallerCustomizations.LoraxTemplates = bootc.LoraxTemplates(sourceInfo.OSRelease)
	img.InstallerCustomizations.LoraxTemplatePackage = bootc.LoraxTemplatePackage(sourceInfo.OSRelease)

	// Potentially KernelInfo is nil when we couldn't read it from the container; handle that so
	// we don't panic
	if sourceInfo.KernelInfo == nil {
		return nil, nil, fmt.Errorf("could not read kernel info from container")
	}

	// kernelVer is used by dracut
	img.KernelVer = sourceInfo.KernelInfo.Version
	img.KernelPath = fmt.Sprintf("lib/modules/%s/vmlinuz", sourceInfo.KernelInfo.Version)
	img.InitramfsPath = fmt.Sprintf("lib/modules/%s/initramfs.img", sourceInfo.KernelInfo.Version)
	img.InstallerHome = "/var/roothome"
	payloadSource := container.SourceSpec{
		Source: payloadRef,
		Name:   payloadRef,
		Local:  local,
	}
	img.InstallerPayload = payloadSource

	installRootfsType, err := disk.NewFSType(bd.defaultFs)
	if err != nil {
		return nil, nil, err
	}
	img.InstallRootfsType = installRootfsType

	mf := manifest.New()

	foundDistro, foundRunner, err := bootc.GetDistroAndRunner(sourceInfo.OSRelease)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to infer distro and runner: %w", err)
	}
	mf.Distro = foundDistro

	_, err = img.InstantiateManifestFromContainer(&mf, []container.SourceSpec{containerSource}, foundRunner, rng)
	return &mf, nil, err
}

func (t *bootcImageType) manifestForGenericISO(options distro.ImageOptions, rng *rand.Rand) (*manifest.Manifest, []string, error) {
	bd := t.arch.distro.(*BootcDistro)
	if bd.imgref == "" {
		return nil, nil, fmt.Errorf("internal error: no base image defined")
	}
	if bd.sourceInfo == nil {
		return nil, nil, fmt.Errorf("internal error: Missing sourceInfo")
	}

	// Set the iso label, must be done before calling isoCustomizations
	if label := bd.sourceInfo.ISOInfo.Label; label != "" {
		t.isoLabel = label
	} else {
		t.isoLabel = bootc.LabelForISO(&bd.sourceInfo.OSRelease, t.arch.Name())
	}

	local := t.useLocalStorage(options)
	containerSource := container.SourceSpec{
		Source: bd.imgref,
		Name:   bd.imgref,
		Local:  local,
	}

	platformi := PlatformFor(t.arch.Name(), bd.sourceInfo.UEFIVendor)
	platformi.ImageFormat = platform.FORMAT_ISO

	img := image.NewContainerBasedIso(platformi, t.Filename(), containerSource, nil)
	if options.Bootc != nil && options.Bootc.InstallerPayloadRef != "" {
		img.PayloadContainer = &container.SourceSpec{
			Source: options.Bootc.InstallerPayloadRef,
			Name:   options.Bootc.InstallerPayloadRef,
			Local:  local,
		}
	}

	// Potentially KernelInfo is nil when we couldn't read it from the container; handle that so
	// we don't panic
	if bd.sourceInfo.KernelInfo == nil {
		return nil, nil, fmt.Errorf("could not read kernel info from container")
	}
	img.KernelPath = fmt.Sprintf("lib/modules/%s/vmlinuz", bd.sourceInfo.KernelInfo.Version)
	img.InitramfsPath = fmt.Sprintf("lib/modules/%s/initramfs.img", bd.sourceInfo.KernelInfo.Version)

	// Setup the iso customizations from the YAML
	var err error
	img.ISOCustomizations, err = isoCustomizations(t, nil, t.arch.arch)
	if err != nil {
		return nil, nil, err
	}
	// TODO This should come from the YAML/ISOCustomizations
	img.RootfsCompression = "zstd"

	img.InstallerCustomizations = manifest.InstallerCustomizations{
		Product:   bd.sourceInfo.OSRelease.Name,
		OSVersion: bd.sourceInfo.OSRelease.VersionID,
		Release:   bd.sourceInfo.OSRelease.VersionID,
	}

	isoi := bd.sourceInfo.ISOInfo
	// TODO These settings really belong in ISOCustomization
	if isoi.Grub2.Default != nil {
		img.InstallerCustomizations.DefaultMenu = *isoi.Grub2.Default
	}
	img.InstallerCustomizations.MenuTimeout = isoi.Grub2.Timeout

	if len(isoi.KernelArgs) > 0 {
		img.KernelOpts = isoi.KernelArgs
	}

	img.Grub2MenuEntries = []manifest.ISOGrub2MenuEntry{}
	for _, entry := range isoi.Grub2.Entries {
		img.Grub2MenuEntries = append(img.Grub2MenuEntries, manifest.ISOGrub2MenuEntry{
			Name:   entry.Name,
			Linux:  entry.Linux,
			Initrd: entry.Initrd,
		})
	}

	mf := manifest.New()

	foundDistro, foundRunner, err := bootc.GetDistroAndRunner(bd.sourceInfo.OSRelease)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to infer distro and runner: %w", err)
	}
	mf.Distro = foundDistro

	_, err = img.InstantiateManifestFromContainer(&mf, []container.SourceSpec{containerSource}, foundRunner, rng)
	return &mf, nil, err
}

func (t *bootcImageType) manifestForBootcISO(bp *blueprint.Blueprint, options distro.ImageOptions, rng *rand.Rand) (*manifest.Manifest, []string, error) {
	bd := t.arch.distro.(*BootcDistro)
	if bd.imgref == "" {
		return nil, nil, fmt.Errorf("internal error: no base image defined")
	}
	if bd.sourceInfo == nil {
		return nil, nil, fmt.Errorf("internal error: missing sourceInfo")
	}

	// The bootc initramfs requires the dmsquash-live and ostree modules in order to boot
	// check for them here so that we can tell the user instead of failing to boot
	ok, err := bd.sourceInfo.HasModules([]string{"ostree", "dmsquash-live", "livenet"})
	if err != nil {
		return nil, nil, fmt.Errorf("internal error: %w", err)
	}
	if !ok {
		return nil, nil, fmt.Errorf("bootc container initramfs requires ostree, dmsquash-live and livenet modules")
	}

	// Set the iso label, must be done before calling isoCustomizations
	if label := bd.sourceInfo.ISOInfo.Label; label != "" {
		t.isoLabel = label
	} else {
		t.isoLabel = bootc.LabelForISO(&bd.sourceInfo.OSRelease, t.arch.Name())
	}

	local := t.useLocalStorage(options)
	containerSource := container.SourceSpec{
		Source: bd.imgref,
		Name:   bd.imgref,
		Local:  local,
	}

	platformi := PlatformFor(t.arch.Name(), bd.sourceInfo.UEFIVendor)
	platformi.ImageFormat = platform.FORMAT_ISO

	img := image.NewBootcISO(platformi, t.Filename(), containerSource)
	var customizations *blueprint.Customizations
	if bp != nil {
		customizations = bp.Customizations
	}

	// NOTE: Only the / partition is needed since the final result is compressed
	//       filesystem. But the intermediate bootc filesystem install needs a size
	//       and partitions.
	rootfsMinSize := max(bd.rootfsMinSize, options.Size)
	pt, err := t.genPartitionTable(customizations, rootfsMinSize, rng)
	if err != nil {
		return nil, nil, err
	}
	img.PartitionTable = pt

	// Setup OSCustomizations
	img.OSCustomizations.Users = users.UsersFromBP(customizations.GetUsers())
	groups, err := customizations.GetGroups()
	if err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Groups = users.GroupsFromBP(groups)
	img.OSCustomizations.SELinux = bd.sourceInfo.SELinuxPolicy
	img.OSCustomizations.BuildSELinux = img.OSCustomizations.SELinux

	if bd.sourceInfo != nil && bd.sourceInfo.MountConfiguration != nil {
		img.DiskCustomizations.MountConfiguration = *bd.sourceInfo.MountConfiguration
	}

	imageConfig, err := expandKernelOptions(t.ImageTypeYAML.ImageConfig(bd.id, t.arch.Name()), bd.id, t.arch.Name())
	if err != nil {
		return nil, nil, err
	}
	if imageConfig != nil {
		img.OSCustomizations.KernelOptionsAppend = imageConfig.KernelOptions
	}
	if kopts := customizations.GetKernel(); kopts != nil && kopts.Append != "" {
		img.OSCustomizations.KernelOptionsAppend = append(img.OSCustomizations.KernelOptionsAppend, kopts.Append)
	}

	// Check Directory/File Customizations are valid
	dc := customizations.GetDirectories()
	fc := customizations.GetFiles()
	if err := blueprint.ValidateDirFileCustomizations(dc, fc); err != nil {
		return nil, nil, err
	}
	if err := blueprint.CheckDirectoryCustomizationsPolicy(dc, policies.OstreeCustomDirectoriesPolicies); err != nil {
		return nil, nil, err
	}
	if err := blueprint.CheckFileCustomizationsPolicy(fc, policies.OstreeCustomFilesPolicies); err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Files, err = blueprint.FileCustomizationsToFsNodeFiles(fc)
	if err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Directories, err = blueprint.DirectoryCustomizationsToFsNodeDirectories(dc)
	if err != nil {
		return nil, nil, err
	}
	// Potentially KernelInfo is nil when we couldn't read it from the container; handle that so
	// we don't panic
	if bd.sourceInfo.KernelInfo == nil {
		return nil, nil, fmt.Errorf("could not read kernel info from container")
	}

	img.KernelVersion = bd.sourceInfo.KernelInfo.Version // needed by BootcRootFS

	// Add the installer payload container as a payload
	if options.Bootc != nil && options.Bootc.InstallerPayloadRef != "" {
		payload := container.SourceSpec{
			Source: options.Bootc.InstallerPayloadRef,
			Name:   options.Bootc.InstallerPayloadRef,
			Local:  local,
		}
		img.PayloadContainers = []container.SourceSpec{payload}
	}

	// Setup the iso customizations from the YAML
	img.ISOCustomizations, err = isoCustomizations(t, nil, t.arch.arch)
	if err != nil {
		return nil, nil, err
	}
	img.InstallerCustomizations = manifest.InstallerCustomizations{
		Product:   bd.sourceInfo.OSRelease.Name,
		OSVersion: bd.sourceInfo.OSRelease.VersionID,
		Release:   bd.sourceInfo.OSRelease.VersionID,
	}

	isoi := bd.sourceInfo.ISOInfo
	if isoi.Grub2.Default != nil {
		// TODO This really belongs in ISOCustomization
		img.InstallerCustomizations.DefaultMenu = *isoi.Grub2.Default
	}
	// TODO This really belongs in ISOCustomization
	img.InstallerCustomizations.MenuTimeout = isoi.Grub2.Timeout

	if len(isoi.KernelArgs) > 0 {
		img.KernelOpts = isoi.KernelArgs
	}

	img.Grub2MenuEntries = []manifest.ISOGrub2MenuEntry{}
	for _, entry := range isoi.Grub2.Entries {
		img.Grub2MenuEntries = append(img.Grub2MenuEntries, manifest.ISOGrub2MenuEntry{
			Name:   entry.Name,
			Linux:  entry.Linux,
			Initrd: entry.Initrd,
		})
	}

	mf := manifest.New()

	foundDistro, foundRunner, err := bootc.GetDistroAndRunner(bd.sourceInfo.OSRelease)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to infer distro and runner: %w", err)
	}
	mf.Distro = foundDistro

	_, err = img.InstantiateManifestFromContainer(&mf, []container.SourceSpec{containerSource}, foundRunner, rng)
	return &mf, nil, err
}

// NewDistroYAMLFrom() returns the distroYAML for the given sourceInfo,
// if no direct match can be found it will it will use the ID_LIKE.
// This should ensure we work on every bootc image that puts a correct
// ID_LIKE= in /etc/os-release
func NewDistroYAMLFrom(loader *Loader, sourceInfo *osinfo.Info) (*DistroYAML, *distro.ID, error) {
	for _, distroID := range append([]string{sourceInfo.OSRelease.ID}, sourceInfo.OSRelease.IDLike...) {
		nameVer := fmt.Sprintf("%s-%s", distroID, sourceInfo.OSRelease.VersionID)
		id, err := distro.ParseID(nameVer)
		if err != nil {
			return nil, nil, err
		}
		distroYAML, err := loader.NewDistroYAML(nameVer)
		if err != nil {
			return nil, nil, err
		}
		if distroYAML != nil {
			return distroYAML, id, nil
		}
	}
	return nil, nil, fmt.Errorf("cannot load distro definitions for %s-%s or any of %v", sourceInfo.OSRelease.ID, sourceInfo.OSRelease.VersionID, sourceInfo.OSRelease.IDLike)
}

func (t *bootcImageType) manifestForLegacyISO(bp *blueprint.Blueprint, options distro.ImageOptions, rng *rand.Rand) (*manifest.Manifest, []string, error) {
	bd := t.arch.distro.(*BootcDistro)
	if bd.imgref == "" {
		return nil, nil, fmt.Errorf("internal error in bootc legacy iso: no base image defined")
	}
	local := t.useLocalStorage(options)
	imgref := bd.imgref
	containerSource := container.SourceSpec{
		Source: imgref,
		Name:   imgref,
		Local:  local,
	}

	archStr := t.arch.Name()
	sourceInfo := bd.sourceInfo

	distroYAML, id, err := NewDistroYAMLFrom(BuiltinLoader(), bd.sourceInfo)
	if err != nil {
		return nil, nil, err
	}

	// XXX: or "bootc-legacy-installer"?
	installerImgTypeName := "bootc-rpm-installer"
	imgType, ok := distroYAML.ImageTypes()[installerImgTypeName]
	if !ok {
		return nil, nil, fmt.Errorf("cannot find image definition for %v", installerImgTypeName)
	}
	installerPkgSet, ok := imgType.PackageSets(*id, archStr)["installer"]
	if !ok {
		return nil, nil, fmt.Errorf("cannot find installer package set for %v", installerImgTypeName)
	}
	installerConfig, err := imgType.InstallerConfig(*id, archStr)
	if err != nil {
		return nil, nil, fmt.Errorf("error in installer config for %s: %w", installerImgTypeName, err)
	}
	if installerConfig == nil {
		return nil, nil, fmt.Errorf("empty installer config for %s", installerImgTypeName)
	}
	var customizations *blueprint.Customizations
	if bp != nil {
		customizations = bp.Customizations
	}

	platformi := PlatformFor(archStr, sourceInfo.UEFIVendor)
	platformi.ImageFormat = platform.FORMAT_ISO

	img := image.NewAnacondaContainerInstallerLegacy(platformi, t.Filename(), containerSource)
	if err := t.initAnacondaInstallerBaseFromSourceInfo(&img.AnacondaInstallerBase, sourceInfo, customizations); err != nil {
		return nil, nil, err
	}
	if opts := buildOptions(t); opts != nil {
		img.BuildOptions = opts
	}
	img.ContainerRemoveSignatures = true
	img.ExtraBasePackages = installerPkgSet
	// our installer customizations come from the distrodefs (unlike in manifestForISO)
	img.InstallerCustomizations.LoraxTemplates = installerConfig.LoraxTemplates
	if installerConfig.LoraxTemplatePackage != nil {
		img.InstallerCustomizations.LoraxTemplatePackage = *installerConfig.LoraxTemplatePackage
	}

	installRootfsType, err := disk.NewFSType(bd.defaultFs)
	if err != nil {
		return nil, nil, err
	}
	img.InstallRootfsType = installRootfsType

	mf := manifest.New()

	foundDistro, foundRunner, err := bootc.GetDistroAndRunner(sourceInfo.OSRelease)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to infer distro and runner: %w", err)
	}
	mf.Distro = foundDistro

	_, err = img.InstantiateManifest(&mf, nil, foundRunner, rng)
	return &mf, nil, err
}

// manifestForPXETar creates a PXE bootable bootc rootfs
func (t *bootcImageType) manifestForPXETar(bp *blueprint.Blueprint, options distro.ImageOptions, rng *rand.Rand) (*manifest.Manifest, []string, error) {
	bd := t.arch.distro.(*BootcDistro)
	if bd.imgref == "" {
		return nil, nil, fmt.Errorf("internal error: no base image defined")
	}

	// The bootc PXE initramfs requires the dmsquash-live and ostree modules in order to boot
	// check for them here so that we can tell the user instead of failing to boot
	ok, err := bd.sourceInfo.HasModules([]string{"ostree", "dmsquash-live", "livenet"})
	if err != nil {
		return nil, nil, fmt.Errorf("internal error: %w", err)
	}
	if !ok {
		return nil, nil, fmt.Errorf("bootc container initramfs requires ostree, dmsquash-live and livenet modules")
	}

	local := t.useLocalStorage(options)
	containerSource := container.SourceSpec{
		Source: bd.imgref,
		Name:   bd.imgref,
		Local:  local,
	}
	buildContainerSource := container.SourceSpec{
		Source: bd.buildImgref,
		Name:   bd.buildImgref,
		Local:  local,
	}

	var customizations *blueprint.Customizations
	if bp != nil {
		customizations = bp.Customizations
	}

	platform := PlatformFor(t.arch.Name(), bd.sourceInfo.UEFIVendor)
	img := image.NewBootcPXEImage(platform, t.Filename(), containerSource, buildContainerSource)
	if opts := buildOptions(t); opts != nil {
		img.BuildOptions = opts
	}
	img.Compression = t.ImageTypeYAML.Compression
	img.OSCustomizations.Subscription = options.Subscription
	img.OSCustomizations.Users = users.UsersFromBP(customizations.GetUsers())

	groups, err := customizations.GetGroups()
	if err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Groups = users.GroupsFromBP(groups)
	img.OSCustomizations.SELinux = bd.sourceInfo.SELinuxPolicy
	img.OSCustomizations.BuildSELinux = img.OSCustomizations.SELinux
	if bd.buildSourceInfo != nil {
		img.OSCustomizations.BuildSELinux = bd.buildSourceInfo.SELinuxPolicy
	}
	if bd.sourceInfo != nil && bd.sourceInfo.MountConfiguration != nil {
		img.DiskCustomizations.MountConfiguration = *bd.sourceInfo.MountConfiguration
	}

	imageConfig, err := expandKernelOptions(t.ImageTypeYAML.ImageConfig(bd.id, t.arch.Name()), bd.id, t.arch.Name())
	if err != nil {
		return nil, nil, err
	}
	if imageConfig != nil {
		img.OSCustomizations.KernelOptionsAppend = imageConfig.KernelOptions
	}
	if kopts := customizations.GetKernel(); kopts != nil && kopts.Append != "" {
		img.OSCustomizations.KernelOptionsAppend = append(img.OSCustomizations.KernelOptionsAppend, kopts.Append)
	}

	// NOTE: Only the / partition is needed since the final result is compressed
	//       filesystem. But the intermediate bootc filesystem install needs a size
	//       and partitions.
	rootfsMinSize := max(bd.rootfsMinSize, options.Size)
	pt, err := t.genPartitionTable(customizations, rootfsMinSize, rng)
	if err != nil {
		return nil, nil, err
	}
	img.PartitionTable = pt

	// Check Directory/File Customizations are valid
	dc := customizations.GetDirectories()
	fc := customizations.GetFiles()
	if err := blueprint.ValidateDirFileCustomizations(dc, fc); err != nil {
		return nil, nil, err
	}
	if err := blueprint.CheckDirectoryCustomizationsPolicy(dc, policies.OstreeCustomDirectoriesPolicies); err != nil {
		return nil, nil, err
	}
	if err := blueprint.CheckFileCustomizationsPolicy(fc, policies.OstreeCustomFilesPolicies); err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Files, err = blueprint.FileCustomizationsToFsNodeFiles(fc)
	if err != nil {
		return nil, nil, err
	}
	img.OSCustomizations.Directories, err = blueprint.DirectoryCustomizationsToFsNodeDirectories(dc)
	if err != nil {
		return nil, nil, err
	}

	// Potentially KernelInfo is nil when we couldn't read it from the container; handle that so
	// we don't panic
	if bd.sourceInfo.KernelInfo == nil {
		return nil, nil, fmt.Errorf("could not read kernel info from container")
	}

	// Used when dracut rebuilds the initramfs in the bootc pipeline
	img.KernelVersion = bd.sourceInfo.KernelInfo.Version

	img.ISOCustomizations, err = isoCustomizations(t, customizations, t.arch.arch)
	if err != nil {
		return nil, nil, err
	}

	mf := manifest.New()
	mf.Distro = manifest.DISTRO_FEDORA
	runner := &runner.Linux{}

	if err := img.InstantiateManifestFromContainers(&mf, []container.SourceSpec{containerSource}, runner, rng); err != nil {
		return nil, nil, err
	}

	return &mf, nil, nil

}

func PlatformFor(archStr, uefiVendor string) *platform.Data {
	archi := common.Must(arch.FromString(archStr))
	platform := &platform.Data{
		Arch:        archi,
		UEFIVendor:  uefiVendor,
		QCOW2Compat: "1.1",
	}
	switch archi {
	case arch.ARCH_X86_64:
		platform.BIOSPlatform = "i386-pc"
	case arch.ARCH_PPC64LE:
		platform.BIOSPlatform = "powerpc-ieee1275"
	case arch.ARCH_S390X:
		platform.ZiplSupport = true
	}
	return platform
}

var (
	// The mountpoint policy for bootc images is more restrictive than the
	// ostree mountpoint policy defined in osbuild/image-builder. It only allows /
	// (for sizing the root partition) and custom mountpoints under /var but
	// not /var itself.

	// Since our policy library doesn't support denying a path while allowing
	// its subpaths (only the opposite), we augment the standard policy check
	// with a simple search through the custom mountpoints to deny /var
	// specifically.
	mountpointPolicy = pathpolicy.NewPathPolicies(map[string]pathpolicy.PathPolicy{
		// allow all existing mountpoints (but no subdirs) to support size customizations
		"/":     {Deny: false, Exact: true},
		"/boot": {Deny: false, Exact: true},

		// /var is not allowed, but we need to allow any subdirectories that
		// are not denied below, so we allow it initially and then check it
		// separately (in checkMountpoints())
		"/var": {Deny: false},

		// /var subdir denials
		"/var/home":     {Deny: true},
		"/var/lock":     {Deny: true}, // symlink to ../run/lock which is on tmpfs
		"/var/mail":     {Deny: true}, // symlink to spool/mail
		"/var/mnt":      {Deny: true},
		"/var/roothome": {Deny: true},
		"/var/run":      {Deny: true}, // symlink to ../run which is on tmpfs
		"/var/srv":      {Deny: true},
		"/var/usrlocal": {Deny: true},
	})

	mountpointMinimalPolicy = pathpolicy.NewPathPolicies(map[string]pathpolicy.PathPolicy{
		// allow all existing mountpoints to support size customizations
		"/":     {Deny: false, Exact: true},
		"/boot": {Deny: false, Exact: true},
	})
)

func (t *bootcImageType) basePartitionTable() (*disk.PartitionTable, error) {
	bd := t.arch.distro.(*BootcDistro)
	// base partition table can come from the container
	if bd.sourceInfo != nil && bd.sourceInfo.PartitionTable != nil {
		return bd.sourceInfo.PartitionTable, nil
	}
	// otherwise we use our YAML
	return t.ImageTypeYAML.PartitionTable(bd.id, t.arch.Name())
}

func (t *bootcImageType) genPartitionTable(customizations *blueprint.Customizations, rootfsMinSize uint64, rng *rand.Rand) (*disk.PartitionTable, error) {
	// XXX: much duplication with generic/imagetype.go:getPartitionTable()
	fsCust := customizations.GetFilesystems()
	diskCust, err := customizations.GetPartitioning()
	if err != nil {
		return nil, fmt.Errorf("error reading disk customizations: %w", err)
	}
	bd := t.arch.distro.(*BootcDistro)
	if bd.containerType.IsAboot() && (bd.sourceInfo == nil || bd.sourceInfo.PartitionTable == nil) {
		return nil, fmt.Errorf("aboot containers require an A/B partition table in disk.yaml")
	}
	basept, err := t.basePartitionTable()
	if err != nil {
		return nil, err
	}
	if basept == nil {
		return nil, fmt.Errorf("pipelines: no partition tables defined for %s", t.arch.Name())
	}

	isUKI := bd.unifiedKernel && !bd.containerType.IsAboot()

	// the user's own customizations, before the embedded ones are applied
	userBootCust := slices.ContainsFunc(fsCust, func(fs blueprint.FilesystemCustomization) bool {
		return fs.Mountpoint == "/boot"
	})
	userDiskCust := diskCust != nil

	// Unified kernels and aboot payloads do not use a separate /boot, even *if*
	// the root filesystem is btrfs or lvm. Otherwise use the default policy.
	if bd.unifiedKernel || bd.containerType.IsAboot() {
		// basept may be the table from the YAML definitions or the container,
		// work on a copy: the changes below modify its policy and partitions
		basept = basept.Clone().(*disk.PartitionTable)
		if basept.Policy == nil {
			basept.Policy = disk.NewDefaultPartitionTablePolicy()
		}
		basept.Policy.EnsureXBOOTLDR = false
		// A partition table that comes from the container is used as-is.
		if isUKI && (bd.sourceInfo == nil || bd.sourceInfo.PartitionTable == nil) {
			if err := setDPSRootPartitionType(basept, t.arch.arch); err != nil {
				return nil, err
			}
			// bootc installs the UKI into the ESP, so the /boot partition
			// of our default table is unnecessary.
			basept.Partitions = slices.DeleteFunc(basept.Partitions, func(p disk.Partition) bool {
				mnt, ok := p.Payload.(disk.Mountable)
				return ok && mnt.GetMountpoint() == "/boot"
			})
		}
	}

	// Embedded disk customization applies if there was no local customization
	if fsCust == nil && diskCust == nil && bd.sourceInfo != nil && bd.sourceInfo.ImageCustomization != nil {
		imageCustomizations := bd.sourceInfo.ImageCustomization

		fsCust = imageCustomizations.GetFilesystems()
		diskCust, err = imageCustomizations.GetPartitioning()
		if err != nil {
			return nil, fmt.Errorf("error reading disk customizations: %w", err)
		}
	}

	// Disk customizations replace the whole table and cannot describe the raw
	// A/B payloads. Keep those partitions and their initial contents in disk.yaml.
	if bd.containerType.IsAboot() && diskCust != nil {
		return nil, fmt.Errorf("disk customizations are not supported for aboot containers: configure the A/B partition table in disk.yaml")
	}

	var partitionTable *disk.PartitionTable
	switch {
	case fsCust != nil && diskCust != nil:
		return nil, fmt.Errorf("cannot combine disk and filesystem customizations")
	case diskCust != nil:
		partitionTable, err = t.genPartitionTableDiskCust(basept, diskCust, rootfsMinSize, rng)
		if err != nil {
			return nil, err
		}
	default:
		partitionTable, err = t.genPartitionTableFsCust(basept, fsCust, rootfsMinSize, rng)
		if err != nil {
			return nil, err
		}
	}

	// A disk customization builds a new partition table, so any /boot in it
	// was asked for by the user.
	if isUKI && (userBootCust || (userDiskCust && partitionTable.FindMountable("/boot") != nil)) {
		return nil, fmt.Errorf("a /boot partition is not supported for bootc containers with a unified kernel (UKI): the UKI is installed into the ESP")
	}

	// XXX: make this generic/configurable
	// Ensure ext4 rootfs has fs-verity enabled
	rootfs := partitionTable.FindMountable("/")
	if rootfs != nil {
		switch elem := rootfs.(type) {
		case *disk.Filesystem:
			if elem.Type == "ext4" {
				elem.MkfsOptions.Verity = true
			}
		}
	}

	return partitionTable, nil
}

// setDPSRootPartitionType sets the Discoverable Partitions Specification
// root type on the partition of "/" in pt.
//
// This is the expected default for images with a UKI, as with "bootc install
// to-disk": the UKI command line normally has no root=, so the initrd finds
// the root filesystem with systemd-gpt-auto-generator, by its partition type.
// It is not a hard requirement: a UKI whose command line has root= boots
// with any type.
func setDPSRootPartitionType(pt *disk.PartitionTable, architecture arch.Arch) error {
	root := pt.FindPartitionForMountpoint("/")
	if root == nil {
		return fmt.Errorf("no root partition in the partition table")
	}
	guid, err := disk.RootPartitionTypeGUID(architecture)
	if err != nil {
		return err
	}
	root.Type = guid
	return nil
}

func (t *bootcImageType) genPartitionTableDiskCust(basept *disk.PartitionTable, diskCust *blueprint.DiskCustomization, rootfsMinSize uint64, rng *rand.Rand) (*disk.PartitionTable, error) {
	if err := diskCust.ValidateLayoutConstraints(); err != nil {
		return nil, fmt.Errorf("cannot use disk customization: %w", err)
	}

	diskCust.MinSize = max(diskCust.MinSize, rootfsMinSize)

	if basept == nil {
		return nil, fmt.Errorf("pipelines: no partition tables defined for %s", t.arch.Name())
	}
	bd := t.arch.distro.(*BootcDistro)
	defaultFSType, err := disk.NewFSType(bd.defaultFs)
	if err != nil {
		return nil, err
	}
	requiredMinSizes, err := calcRequiredDirectorySizes(diskCust, rootfsMinSize)
	if err != nil {
		return nil, err
	}
	partOptions := &disk.CustomPartitionTableOptions{
		PartitionTableType: basept.Type,
		// XXX: not setting/defaults will fail to boot with btrfs/lvm
		BootMode:         t.BootMode(),
		DefaultFSType:    defaultFSType,
		RequiredMinSizes: requiredMinSizes,
		Architecture:     t.arch.arch,
		ESPSize:          basept.ESPSize(),
	}
	// With a unified kernel, don't auto-create a /boot for btrfs or LVM
	// either, see genPartitionTable().
	var policy *disk.PartitionTablePolicy
	if bd.unifiedKernel {
		policy = basept.Policy
	}
	return disk.NewCustomPartitionTable(diskCust, partOptions, policy, rng)
}

func (t *bootcImageType) genPartitionTableFsCust(basept *disk.PartitionTable, fsCust []blueprint.FilesystemCustomization, rootfsMinSize uint64, rng *rand.Rand) (*disk.PartitionTable, error) {
	if basept == nil {
		return nil, fmt.Errorf("pipelines: no partition tables defined for %s", t.arch.Name())
	}

	partitioningMode := partition.RawPartitioningMode
	bd := t.arch.distro.(*BootcDistro)
	if bd.defaultFs == "btrfs" {
		partitioningMode = partition.BtrfsPartitioningMode
	}
	if err := checkFilesystemCustomizations(fsCust, partitioningMode); err != nil {
		return nil, err
	}
	fsCustomizations := updateFilesystemSizes(fsCust, rootfsMinSize)

	imageSize := t.ImageTypeYAML.DefaultSize
	if basept.Size != 0 {
		imageSize = basept.Size
	}
	if t.ImageTypeYAML.DiskImageGiBAligned {
		imageSize = datasizes.Size((uint64(imageSize) + uint64(datasizes.GiB) - 1) &^ (uint64(datasizes.GiB) - 1))
	}

	return disk.NewPartitionTable(basept, fsCustomizations, imageSize, partitioningMode, t.arch.arch, nil, bd.defaultFs, rng)
}

func checkMountpoints(filesystems []blueprint.FilesystemCustomization, policy *pathpolicy.PathPolicies) error {
	errs := []error{}
	for _, fs := range filesystems {
		if err := policy.Check(fs.Mountpoint); err != nil {
			errs = append(errs, err)
		}
		if fs.Mountpoint == "/var" {
			// this error message is consistent with the errors returned by policy.Check()
			// TODO: remove trailing space inside the quoted path when the function is fixed in osbuild/image-builder.
			errs = append(errs, fmt.Errorf(`path "/var" is not allowed`))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("the following errors occurred while validating custom mountpoints:\n%w", errors.Join(errs...))
	}
	return nil
}

// calcRequiredDirectorySizes will calculate the minimum sizes for /
// for disk customizations. We need this because with advanced partitioning
// we never grow the rootfs to the size of the disk (unlike the tranditional
// filesystem customizations).
//
// So we need to go over the customizations and ensure the min-size for "/"
// is at least rootfsMinSize.
//
// Note that a custom "/usr" is not supported in image mode so splitting
// rootfsMinSize between / and /usr is not a concern.
func calcRequiredDirectorySizes(distCust *blueprint.DiskCustomization, rootfsMinSize uint64) (map[string]datasizes.Size, error) {
	// XXX: this has *way* too much low-level knowledge about the
	// inner workings of blueprint.DiskCustomizations plus when
	// a new type it needs to get added here too, think about
	// moving into "images" instead (at least partly)
	mounts := map[string]uint64{}
	for _, part := range distCust.Partitions {
		switch part.Type {
		case "", "plain":
			mounts[part.Mountpoint] = part.MinSize
		case "lvm":
			for _, lv := range part.LogicalVolumes {
				mounts[lv.Mountpoint] = part.MinSize
			}
		case "btrfs":
			for _, subvol := range part.Subvolumes {
				mounts[subvol.Mountpoint] = part.MinSize
			}
		default:
			return nil, fmt.Errorf("unknown disk customization type %q", part.Type)
		}
	}
	// ensure rootfsMinSize is respected
	return map[string]datasizes.Size{
		"/": datasizes.Size(max(rootfsMinSize, mounts["/"])),
	}, nil
}

func checkFilesystemCustomizations(fsCustomizations []blueprint.FilesystemCustomization, ptmode partition.PartitioningMode) error {
	var policy *pathpolicy.PathPolicies
	switch ptmode {
	case partition.BtrfsPartitioningMode:
		// btrfs subvolumes are not supported at build time yet, so we only
		// allow / and /boot to be customized when building a btrfs disk (the
		// minimal policy)
		policy = mountpointMinimalPolicy
	default:
		policy = mountpointPolicy
	}
	if err := checkMountpoints(fsCustomizations, policy); err != nil {
		return err
	}
	return nil
}

// updateFilesystemSizes updates the size of the root filesystem customization
// based on the minRootSize. The new min size whichever is larger between the
// existing size and the minRootSize. If the root filesystem is not already
// configured, a new customization is added.
func updateFilesystemSizes(fsCustomizations []blueprint.FilesystemCustomization, minRootSize uint64) []blueprint.FilesystemCustomization {
	updated := make([]blueprint.FilesystemCustomization, len(fsCustomizations), len(fsCustomizations)+1)
	hasRoot := false
	for idx, fsc := range fsCustomizations {
		updated[idx] = fsc
		if updated[idx].Mountpoint == "/" {
			updated[idx].MinSize = max(updated[idx].MinSize, minRootSize)
			hasRoot = true
		}
	}

	if !hasRoot {
		// no root customization found: add it
		updated = append(updated, blueprint.FilesystemCustomization{Mountpoint: "/", MinSize: minRootSize})
	}
	return updated
}

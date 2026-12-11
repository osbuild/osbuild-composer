// package defs contain the distro definitions used by the "images" library
package defs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v3"

	"github.com/osbuild/image-builder/data/distrodefs"
	"github.com/osbuild/image-builder/internal/common"
	"github.com/osbuild/image-builder/internal/environment"
	"github.com/osbuild/image-builder/pkg/arch"
	"github.com/osbuild/image-builder/pkg/customizations/oscap"
	"github.com/osbuild/image-builder/pkg/datasizes"
	"github.com/osbuild/image-builder/pkg/disk"
	"github.com/osbuild/image-builder/pkg/disk/partition"
	"github.com/osbuild/image-builder/pkg/distro"
	"github.com/osbuild/image-builder/pkg/experimentalflags"
	"github.com/osbuild/image-builder/pkg/image"
	"github.com/osbuild/image-builder/pkg/manifest"
	"github.com/osbuild/image-builder/pkg/olog"
	"github.com/osbuild/image-builder/pkg/platform"
	"github.com/osbuild/image-builder/pkg/rpmmd"
	"github.com/osbuild/image-builder/pkg/runner"

	"github.com/supakeen/yamlplus"
)

var (
	ErrNoPartitionTableForImgType = errors.New("no partition table for image type")
	ErrNoPartitionTableForArch    = errors.New("no partition table for arch")
	ErrNoDefaultFs                = errors.New("no default fs set")
)

// this can be overriden in tests
var defaultDataFS fs.FS = distrodefs.Data

func dataFS() fs.FS {
	dataFS := defaultDataFS
	if overrideDir := experimentalflags.String("yamldir"); overrideDir != "" {
		olog.Printf("WARNING: using experimental override dir %q", overrideDir)
		dataFS = os.DirFS(overrideDir)
	}
	return dataFS
}

type Loader struct {
	fs fs.FS
}

func NewLoader(fsys fs.FS) *Loader {
	return &Loader{fs: fsys}
}

// BuiltinLoader returns a Loader for the embedded distrodefs FS,
// with the experimental yamldir override applied if it exists
func BuiltinLoader() *Loader {
	return NewLoader(dataFS())
}

// distrosYAML defines all supported YAML based distributions, since this can
// come from multiple sources we should make sure that we only have things in
// here that are easily merged
type distrosYAML struct {
	Distros []DistroYAML
}

type DistroYAML struct {
	// Match can be used to match/transform a given name
	// into the canonical <distro>-<major>{,.<minor>} form.
	// E.g.
	//   (?P<distro>rhel)-(?P<major>8)\.?(?P<minor>[0-9]+)
	// will support a format like e.g. rhel-810 and rhel-8.10
	Match string `yaml:"match"`

	// The distro metadata, can contain go text template strings
	// for {{.Major}}, {{.Minor}} which will be expanded by the
	// upper layers.
	Name             string            `yaml:"name"`
	Codename         string            `yaml:"codename"`
	Vendor           string            `yaml:"vendor"`
	Preview          bool              `yaml:"preview"`
	OsVersion        string            `yaml:"os_version"`
	ReleaseVersion   string            `yaml:"release_version"`
	ModulePlatformID string            `yaml:"module_platform_id"`
	Product          string            `yaml:"product"`
	Runner           runner.RunnerConf `yaml:"runner"`

	// ISOLabelTmpl can contain {{.Product}},{{.OsVersion}},{{.Arch}},{{.ISOLabel}}
	ISOLabelTmpl string `yaml:"iso_label_tmpl"`

	DefaultFSType disk.FSType `yaml:"default_fs_type"`

	// directory with the actual image defintions, we separate that
	// so that we can point the "centos-10" distro to the "./rhel-10"
	// image types file/directory.
	DefsPath string `yaml:"defs_path"`

	BootstrapContainers map[arch.Arch]string   `yaml:"bootstrap_containers"`
	BootstrapPkgs       map[arch.Arch][]string `yaml:"bootstrap_packages"`

	OscapProfilesAllowList []oscap.Profile `yaml:"oscap_profiles_allowlist"`

	imageTypes map[string]ImageTypeYAML
	// distro wide default image config
	DistroImageConfig *distroImageConfig `yaml:"image_config,omitempty"`

	// ignore the given image types & override tweaks
	Conditions map[string]distroConditions `yaml:"conditions"`

	// XXX: remove this in favor of a better abstraction, this
	// is currently needed because the manifest pkg has conditionals
	// based on the distro, ideally it would not have this but
	// here we are.
	DistroLike manifest.Distro `yaml:"distro_like"`

	// set by the loader
	ID     distro.ID
	loader *Loader

	Tweaks *distro.Tweaks `yaml:"tweaks"`
}

func (d *DistroYAML) ImageTypes() map[string]ImageTypeYAML {
	return d.imageTypes
}

// ImageConfig returns the distro wide default ImageConfig.
//
// Each ImageType gets this as their default ImageConfig.
func (d *DistroYAML) ImageConfig() *distro.ImageConfig {
	if d.DistroImageConfig != nil {
		return d.DistroImageConfig.For(d.ID)
	}
	return nil
}

func (d *DistroYAML) SkipImageType(imgTypeName, archName string) bool {
	for _, cond := range d.Conditions {
		if cond.When.Eval(d.ID, archName) && slices.Contains(cond.IgnoreImageTypes, imgTypeName) {
			return true
		}
	}

	return false
}

func (d *DistroYAML) runTemplates(id distro.ID) error {
	var errs []error
	subs := func(inp string) string {
		var buf bytes.Buffer
		templ, err := template.New("").Parse(inp)
		if err != nil {
			errs = append(errs, err)
			return inp
		}
		if err := templ.Execute(&buf, id); err != nil {
			errs = append(errs, err)
			return inp
		}
		return buf.String()
	}
	d.Name = subs(d.Name)
	d.OsVersion = subs(d.OsVersion)
	d.ReleaseVersion = subs(d.ReleaseVersion)
	d.ModulePlatformID = subs(d.ModulePlatformID)
	d.Runner.Name = subs(d.Runner.Name)
	for a := range d.BootstrapContainers {
		d.BootstrapContainers[a] = subs(d.BootstrapContainers[a])
	}

	return errors.Join(errs...)
}

func (d *DistroYAML) GetTweaks() *distro.Tweaks {
	tweaks := d.Tweaks
	for _, cond := range d.Conditions {
		if cond.When.Eval(d.ID, "") {
			tweaks = tweaks.InheritFrom(cond.Tweaks)
		}
	}
	return tweaks
}

// Load all YAML files directly in the root of the definitions filesystem. Each
// file is read in sorted order and the entries found under the `distros` key
// are appended together.
// Note that files are read separately from each other, so anchors and other
// references can only be done within the same file.
func (l *Loader) loadDistros() (*distrosYAML, error) {
	dents, err := fs.Glob(l.fs, "*.yaml")
	if err != nil {
		return nil, err
	}

	var allDistros distrosYAML

	for _, name := range dents {
		f, err := l.fs.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		decoder := yaml.NewDecoder(f)
		decoder.KnownFields(true)

		var distros distrosYAML
		if err := decoder.Decode(&distros); err != nil {
			return nil, err
		}

		allDistros.Distros = append(allDistros.Distros, distros.Distros...)
	}

	return &allDistros, nil
}

// NewDistroYAML return the given distro or nil if the distro is not
// found. This mimics the "distrofactory.GetDistro() interface.
//
// Note that eventually we want something like "Distros()" instead
// that returns all known distros but for now we keep compatibility
// with the way distrofactory/reporegistry work which is by defining
// distros via repository files.
func NewDistroYAML(nameVer string) (*DistroYAML, error) {
	return BuiltinLoader().NewDistroYAML(nameVer)
}

func (l *Loader) NewDistroYAML(nameVer string) (*DistroYAML, error) {
	foundDistro, err := l.LoadDistroWithoutImageTypes(nameVer)
	if err != nil {
		return nil, err
	}
	if foundDistro == nil {
		return nil, nil
	}

	if err := foundDistro.LoadImageTypes(); err != nil {
		return nil, err
	}
	return foundDistro, nil
}

func LoadDistroWithoutImageTypes(nameVer string) (*DistroYAML, error) {
	return BuiltinLoader().LoadDistroWithoutImageTypes(nameVer)
}

func (l *Loader) LoadDistroWithoutImageTypes(nameVer string) (*DistroYAML, error) {
	distros, err := l.loadDistros()
	if err != nil {
		return nil, err
	}

	var foundDistro *DistroYAML
	for _, distro := range distros.Distros {
		if distro.Name == nameVer {
			foundDistro = &distro
			break
		}

		found, err := matchAndNormalize(distro.Match, nameVer)
		if err != nil {
			return nil, err
		}
		if found != "" {
			foundDistro = &distro
			// nameVer must be replaced with normalized name
			nameVer = found
			break
		}
	}
	if foundDistro == nil {
		return nil, nil
	}

	// having "foundDistro.id" avoid re-parsing this in the various helpers
	id, err := distro.ParseID(nameVer)
	if err != nil {
		return nil, err
	}
	foundDistro.ID = *id
	foundDistro.ID.ImageID = experimentalflags.String("image-id")
	foundDistro.ID.ImageVersion = experimentalflags.String("image-version")
	foundDistro.loader = l
	if err := foundDistro.runTemplates(*id); err != nil {
		return nil, err
	}

	return foundDistro, err
}

func (d *DistroYAML) LoadImageTypes() error {
	if d.loader == nil {
		return fmt.Errorf("called on DistroYAML without a loader")
	}

	var configs []imageTypesYAML
	var err error

	if yamlplus := experimentalflags.Bool("yamlplus"); yamlplus {
		configs, err = d.loader.loadImageTypeConfigsPlus(d)
	} else {
		configs, err = d.loader.loadImageTypeConfigs(d)
	}

	if err != nil {
		return err
	}
	return mergeImageTypeConfigs(d, configs)
}

func (l *Loader) loadImageTypeConfigs(d *DistroYAML) ([]imageTypesYAML, error) {
	files, err := fs.Glob(l.fs, filepath.Join(d.DefsPath, "[^_]*.yaml"))
	if err != nil {
		return nil, err
	}

	sharedPath := filepath.Join(d.DefsPath, "_shared.yaml")
	sharedContent, _ := fs.ReadFile(l.fs, sharedPath)

	configs := make([]imageTypesYAML, 0, len(files))
	for _, fileName := range files {
		f, err := l.fs.Open(fileName)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		var reader io.Reader = f
		if len(sharedContent) > 0 {
			reader = io.MultiReader(bytes.NewReader(sharedContent), f)
		}

		var toplevel imageTypesYAML

		decoder := yaml.NewDecoder(reader)
		decoder.KnownFields(true)
		decodeErr := decoder.Decode(&toplevel)
		if decodeErr != nil {
			return nil, decodeErr
		}

		configs = append(configs, toplevel)
	}

	return configs, nil
}

func (l *Loader) loadImageTypeConfigsPlus(d *DistroYAML) ([]imageTypesYAML, error) {
	files, err := fs.Glob(l.fs, filepath.Join(d.DefsPath, "[^_]*.yaml"))
	if err != nil {
		return nil, err
	}

	commonPath := filepath.Join(d.DefsPath, "_common.yaml")
	commonContent, _ := fs.ReadFile(l.fs, commonPath)

	configs := make([]imageTypesYAML, 0, len(files))
	for _, fileName := range files {
		f, err := l.fs.Open(fileName)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		var reader io.Reader = f
		if len(commonContent) > 0 {
			reader = io.MultiReader(bytes.NewReader(commonContent), f)
		}

		loader := yamlplus.NewLoader(l.fs)
		if err = loader.RegisterRecursively("."); err != nil {
			return nil, err
		}

		var toplevel imageTypesYAML

		decoder := loader.NewDecoder(reader)
		decoder.KnownFields(true)
		decodeErr := decoder.Decode(&toplevel)
		if decodeErr != nil {
			return nil, decodeErr
		}

		configs = append(configs, toplevel)
	}

	return configs, nil
}

func mergeImageTypeConfigs(d *DistroYAML, configs []imageTypesYAML) error {
	imageTypes := make(map[string]ImageTypeYAML)
	for _, cfg := range configs {
		for name, v := range cfg.ImageTypes {
			if _, exists := imageTypes[name]; exists {
				return fmt.Errorf("duplicate image type %s found", name)
			}
			v.name = name
			if err := v.runTemplates(d); err != nil {
				return err
			}
			if err := v.setupDefaultFS(d.DefaultFSType.String()); err != nil {
				return err
			}

			imageTypes[name] = v
		}
	}

	if len(imageTypes) > 0 {
		d.imageTypes = imageTypes
	}

	return nil
}

// imageTypesYAML describes the image types for a given distribution
// family. Note that multiple distros may use the same image types,
// e.g. centos/rhel
type imageTypesYAML struct {
	ImageTypes map[string]ImageTypeYAML `yaml:"image_types"`
	Common     map[string]any           `yaml:".common,omitempty"`
	Shared     map[string]any           `yaml:".shared,omitempty"`
}

type distroImageConfig struct {
	Default    *distro.ImageConfig                     `yaml:"default"`
	Conditions map[string]*distroImageConfigConditions `yaml:"conditions,omitempty"`
}

// multiple whenConditions are considred AND
type whenCondition struct {
	DistroName            string `yaml:"distro_name,omitempty"`
	NotDistroName         string `yaml:"not_distro_name,omitempty"`
	Architecture          string `yaml:"arch,omitempty"`
	NotArchitecture       string `yaml:"not_arch,omitempty"`
	VersionLessThan       string `yaml:"version_less_than,omitempty"`
	VersionGreaterOrEqual string `yaml:"version_greater_or_equal,omitempty"`
	VersionEqual          string `yaml:"version_equal,omitempty"`
}

func (wc *whenCondition) Eval(id distro.ID, archStr string) bool {
	match := true

	if wc.DistroName != "" {
		match = match && (wc.DistroName == id.Name)
	}
	if wc.NotDistroName != "" {
		match = match && (wc.NotDistroName != id.Name)
	}
	if wc.Architecture != "" {
		match = match && (wc.Architecture == archStr)
	}
	if wc.NotArchitecture != "" {
		match = match && (wc.NotArchitecture != archStr)
	}
	if wc.VersionLessThan != "" {
		match = match && (common.VersionLessThan(versionStringForVerCmp(id), wc.VersionLessThan))
	}
	if wc.VersionGreaterOrEqual != "" {
		match = match && (common.VersionGreaterThanOrEqual(versionStringForVerCmp(id), wc.VersionGreaterOrEqual))
	}
	if wc.VersionEqual != "" {
		match = match && (id.VersionString() == wc.VersionEqual)
	}

	return match
}

func (di *distroImageConfig) For(id distro.ID) *distro.ImageConfig {
	imgConfig := di.Default

	if di.Conditions != nil {
		for _, cond := range di.Conditions {
			// distro image config cannot have architecure
			// specific conditions
			arch := ""
			if cond.When.Eval(id, arch) {
				imgConfig = cond.ShallowMerge.InheritFrom(imgConfig)
			}
		}
	}

	return imgConfig
}

type distroImageConfigConditions struct {
	When         whenCondition       `yaml:"when,omitempty"`
	ShallowMerge *distro.ImageConfig `yaml:"shallow_merge,omitempty"`
}

type distroConditions struct {
	When             *whenCondition `yaml:"when"`
	IgnoreImageTypes []string       `yaml:"ignore_image_types"`
	Tweaks           *distro.Tweaks `yaml:"tweaks"`
}

type ImageTypeYAML struct {
	// This maps "pkgsKey" to their package sets. The
	// map key here is a string that can either be:
	// - "os": packages for the os
	// - "installer": packages for the installer
	// - "container": extra package into an iot container
	//
	// - "blueprint": unused AFAICT
	// - "build": unused AFAICT
	// Note that this does not directly maps to pipeline names
	// but we should look into making it so.
	PackageSetsYAML map[string][]packageSet `yaml:"package_sets"`
	// archStr->partitionTable
	PartitionTables map[string]*disk.PartitionTable `yaml:"partition_table"`
	// override specific aspects of the partition table
	PartitionTablesOverrides *partitionTablesOverrides `yaml:"partition_tables_override"`

	ImageConfigYAML     imageConfig     `yaml:"image_config,omitempty"`
	InstallerConfigYAML installerConfig `yaml:"installer_config,omitempty"`
	ISOConfigYAML       isoConfig       `yaml:"iso_config,omitempty"`
	DiskConfigYAML      diskConfig      `yaml:"disk_config,omitempty"`

	Filename    string                      `yaml:"filename"`
	MimeType    string                      `yaml:"mime_type"`
	Compression string                      `yaml:"compression"`
	Environment environment.EnvironmentConf `yaml:"environment"`
	Bootable    bool                        `yaml:"bootable"`

	BootISO                 bool `yaml:"boot_iso"`
	UseLegacyAnacondaConfig bool `yaml:"use_legacy_anaconda_config"`

	ISOLabel string `yaml:"iso_label"`
	// XXX: or iso_variant?
	Variant string `yaml:"variant"`

	OSTree struct {
		Name       string `yaml:"name"`
		RemoteName string `yaml:"remote_name"`
		Ref        string `yaml:"ref"`
		URL        string `yaml:"url"`
	} `yaml:"ostree"`
	// XXX: rhel-8 uses this
	UseOstreeRemotes bool `yaml:"use_ostree_remotes"`

	DefaultSize datasizes.Size `yaml:"default_size"`
	// the image func name: disk,container,live-installer,...
	Image                  string                    `yaml:"image_func"`
	Exports                []string                  `yaml:"exports"`
	RequiredPartitionSizes map[string]datasizes.Size `yaml:"required_partition_sizes"`

	InternalPlatforms []platform.Data    `yaml:"platforms"`
	PlatformsOverride *platformsOverride `yaml:"platforms_override"`

	NameAliases []string `yaml:"name_aliases"`

	InstallWeakDeps *bool `yaml:"install_weak_deps"`

	DiskImageVPCForceSize *bool `yaml:"disk_image_vpc_force_size"`
	DiskImageGiBAligned   bool  `yaml:"disk_image_gib_aligned"`

	SupportedPartitioningModes []partition.PartitioningMode `yaml:"supported_partitioning_modes"`

	Blueprint struct {
		SupportedOptions []string `yaml:"supported_options"`
		RequiredOptions  []string `yaml:"required_options"`
	} `yaml:"blueprint"`

	Extras extrasYAML `yaml:"extras,omitempty"`

	// name is set by the loader
	name string
}

type extrasYAML struct {
	Sysexts    map[string]sysextDef    `yaml:"sysexts,omitempty"`
	Partitions map[string]partitionDef `yaml:"partitions,omitempty"`
	Files      map[string]fileDef      `yaml:"files,omitempty"`
}

type packageConfDef struct {
	Standalone   bool               `yaml:"standalone,omitempty"`
	Repositories []rpmmd.Repository `yaml:"repositories,omitempty"`
}

type sysextDef struct {
	Format           string              `yaml:"format"`
	Paths            []string            `yaml:"paths,omitempty"`
	ExcludePaths     []string            `yaml:"exclude_paths,omitempty"`
	PackageSets      []packageSet        `yaml:"package_sets"`
	PackageConf      packageConfDef      `yaml:"package_conf,omitempty"`
	ExtensionRelease extensionReleaseDef `yaml:"extension_release,omitempty"`
}

type extensionReleaseDef struct {
	Name                 string `yaml:"name,omitempty"`
	Strict               *bool  `yaml:"strict,omitempty"`
	IncludeImageMetadata bool   `yaml:"include_image_metadata,omitempty"`
}

type partitionDef struct {
	Mountpoint  string `yaml:"mountpoint"`
	Filename    string `yaml:"filename,omitempty"`
	Compression string `yaml:"compression,omitempty"`
}

type fileDef struct {
	Path        string `yaml:"path"`
	Filename    string `yaml:"filename,omitempty"`
	Compression string `yaml:"compression,omitempty"`
}

func (it *ImageTypeYAML) IsOSTreeBasedImageType() bool {
	return it.OSTree.Name != "" || it.OSTree.RemoteName != "" || it.OSTree.Ref != "" || it.OSTree.URL != ""
}

func (it *ImageTypeYAML) Name() string {
	return it.name
}

func (it *ImageTypeYAML) PlatformsFor(id distro.ID) ([]platform.Data, error) {
	pl := it.InternalPlatforms
	if it.PlatformsOverride != nil {
		var nMatches int
		for _, cond := range it.PlatformsOverride.Conditions {
			// arch does not make sense for platform overrides
			arch := ""
			if cond.When.Eval(id, arch) {
				pl = cond.Override
				nMatches++
			}
		}
		if nMatches > 1 {
			return nil, fmt.Errorf("platform conditionals for image type %q should match only once but matched %v times", it.Name(), nMatches)
		}
	}
	return pl, nil
}

func (it *ImageTypeYAML) runTemplates(distro *DistroYAML) error {
	var data any
	// set the DistroVendor in the struct only if its actually
	// set, this ensures that the template execution fails if the
	// template is used by the user has not set it
	if distro.Vendor != "" {
		data = struct {
			DistroVendor string
		}{
			DistroVendor: distro.Vendor,
		}
	}
	subs := func(inp string) (string, error) {
		templ, err := template.New("uefi-vendor").Parse(inp)
		templ.Option("missingkey=error")
		if err != nil {
			return "", fmt.Errorf(`cannot parse template for "vendor" field: %w`, err)
		}
		var buf bytes.Buffer
		if err := templ.Execute(&buf, data); err != nil {
			return "", fmt.Errorf(`cannot execute template for "vendor" field (is it set?): %w`, err)
		}
		return buf.String(), nil
	}
	for idx := range it.InternalPlatforms {
		newVendor, err := subs(it.InternalPlatforms[idx].UEFIVendor)
		if err != nil {
			return err
		}
		it.InternalPlatforms[idx].UEFIVendor = newVendor
	}
	if it.PlatformsOverride != nil {
		for _, cond := range it.PlatformsOverride.Conditions {
			for idx := range cond.Override {
				newVendor, err := subs(cond.Override[idx].UEFIVendor)
				if err != nil {
					return err
				}
				cond.Override[idx].UEFIVendor = newVendor
			}
		}
	}

	if err := it.templatePartitionLabels(distro); err != nil {
		return err
	}

	return nil
}

func (it *ImageTypeYAML) templatePartitionLabels(d *DistroYAML) error {
	subsLabels := func(pts map[string]*disk.PartitionTable) error {
		for archName, pt := range pts {
			subs := struct {
				Arch   string
				Distro distro.ID
			}{
				Arch:   archName,
				Distro: d.ID,
			}
			for idx := range pt.Partitions {
				p := &pt.Partitions[idx]
				if !strings.Contains(p.Label, "{{") {
					continue
				}
				templ, err := template.New("part-label").Option("missingkey=error").Parse(p.Label)
				if err != nil {
					return fmt.Errorf("cannot parse template for partition label %q: %w", p.Label, err)
				}
				var buf bytes.Buffer
				if err := templ.Execute(&buf, subs); err != nil {
					return fmt.Errorf("cannot execute template for partition label %q: %w", p.Label, err)
				}
				p.Label = buf.String()
			}
		}
		return nil
	}
	if err := subsLabels(it.PartitionTables); err != nil {
		return err
	}
	if it.PartitionTablesOverrides != nil {
		for _, cond := range it.PartitionTablesOverrides.Conditions {
			if err := subsLabels(cond.Override); err != nil {
				return err
			}
		}
	}
	return nil
}

func (it *ImageTypeYAML) setupDefaultFS(distroDefaultFS string) error {
	subs := func(pts map[string]*disk.PartitionTable) error {
		for _, pt := range pts {
			err := pt.ForEachMountable(func(mnt disk.Mountable, _ []disk.Entity) error {
				elem, ok := mnt.(*disk.Filesystem)
				if !ok {
					return nil
				}
				if elem.Type != "" {
					return nil
				}
				if distroDefaultFS == "" {
					return fmt.Errorf("%w: mount %q requires a filesystem but none set", ErrNoDefaultFs, mnt.GetMountpoint())
				}
				// XXX: this is really the wrong layer, we need to move this into disk
				// btrfs cannot be on /boot, we need to select a conservative option here instead
				if mnt.GetMountpoint() == "/boot" && distroDefaultFS == "btrfs" {
					elem.Type = "ext4"
					return nil
				}
				elem.Type = distroDefaultFS
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	// we need to update both the partition tables and all
	// partition tables overrides
	if err := subs(it.PartitionTables); err != nil {
		return err
	}
	if it.PartitionTablesOverrides != nil {
		for _, cond := range it.PartitionTablesOverrides.Conditions {
			if err := subs(cond.Override); err != nil {
				return err
			}
		}
	}

	return nil
}

type platformsOverride struct {
	Conditions map[string]*conditionsPlatforms `yaml:"conditions,omitempty"`
}

type conditionsPlatforms struct {
	When     whenCondition   `yaml:"when,omitempty"`
	Override []platform.Data `yaml:"override"`
}

type imageConfig struct {
	*distro.ImageConfig `yaml:",inline"`
	Conditions          map[string]*conditionsImgConf `yaml:"conditions,omitempty"`
}

type conditionsImgConf struct {
	When         whenCondition       `yaml:"when,omitempty"`
	ShallowMerge *distro.ImageConfig `yaml:"shallow_merge"`
}

type installerConfig struct {
	*distro.InstallerConfig `yaml:",inline"`
	Conditions              map[string]*conditionsInstallerConf `yaml:"conditions,omitempty"`
}

type isoConfig struct {
	*distro.ISOConfig `yaml:",inline"`
	Conditions        map[string]*conditionsISOConf `yaml:"conditions,omitempty"`
}

type diskConfig struct {
	*distro.DiskConfig `yaml:",inline"`
	Conditions         map[string]*conditionsDiskConf `yaml:"conditions,omitempty"`
}

type conditionsInstallerConf struct {
	When         whenCondition           `yaml:"when,omitempty"`
	ShallowMerge *distro.InstallerConfig `yaml:"shallow_merge,omitempty"`
}

type conditionsISOConf struct {
	When         whenCondition     `yaml:"when,omitempty"`
	ShallowMerge *distro.ISOConfig `yaml:"shallow_merge,omitempty"`
}

type conditionsDiskConf struct {
	When         whenCondition      `yaml:"when,omitempty"`
	ShallowMerge *distro.DiskConfig `yaml:"shallow_merge,omitempty"`
}

type packageSet struct {
	Include    []string                     `yaml:"include"`
	Exclude    []string                     `yaml:"exclude"`
	Conditions map[string]*pkgSetConditions `yaml:"conditions,omitempty"`
}

type pkgSetConditions struct {
	When   whenCondition `yaml:"when,omitempty"`
	Append struct {
		Include []string `yaml:"include"`
		Exclude []string `yaml:"exclude"`
	} `yaml:"append,omitempty"`
}

type partitionTablesOverrides struct {
	Conditions map[string]*partitionTablesOverwriteCondition `yaml:"conditions"`
}

type partitionTablesOverwriteCondition struct {
	When     whenCondition                   `yaml:"when,omitempty"`
	Override map[string]*disk.PartitionTable `yaml:"override"`
}

// versionStringForVerCmp is a special version string for our version
// compare that will assume that any version with no minor is
// automatically higher than any compare with a minor version.
//
// The rational is that "centos-9" is always higher than any "rhel-9.X"
// version for our version compare (centos is always "rolling").
//
// TODO: this should become an explicit chose in "imagetypes.yaml" but until
// we have everything converted to defs.Distro accessing the properites
// from an image type is very hard so we start here.
func versionStringForVerCmp(u distro.ID) string {
	if u.MinorVersion == -1 {
		u.MinorVersion = 999
	}
	return u.VersionString()
}

// PackageSets loads the PackageSets from the yaml source file
// discovered via the imagetype.
func (imgType *ImageTypeYAML) PackageSets(id distro.ID, archName string) map[string]rpmmd.PackageSet {
	res := make(map[string]rpmmd.PackageSet)
	for key, pkgSets := range imgType.PackageSetsYAML {
		var rpmmdPkgSet rpmmd.PackageSet
		for _, pkgSet := range pkgSets {
			rpmmdPkgSet = rpmmdPkgSet.Append(rpmmd.PackageSet{
				Include: pkgSet.Include,
				Exclude: pkgSet.Exclude,
			})

			if pkgSet.Conditions != nil {
				for _, cond := range pkgSet.Conditions {
					if cond.When.Eval(id, archName) {
						rpmmdPkgSet = rpmmdPkgSet.Append(rpmmd.PackageSet{
							Include: cond.Append.Include,
							Exclude: cond.Append.Exclude,
						})
					}
				}
			}
		}
		// mostly for tests
		slices.Sort(rpmmdPkgSet.Include)
		slices.Sort(rpmmdPkgSet.Exclude)
		res[key] = rpmmdPkgSet
	}

	return res
}

// SysextDef holds a resolved sysext definition with its name and packages.
type SysextDef struct {
	Name                   string
	Format                 string
	Paths                  []string
	ExcludePaths           []string
	Packages               rpmmd.PackageSet
	Standalone             bool
	ExtensionReleaseName   string
	ExtensionReleaseStrict *bool
	IncludeImageMetadata   bool
}

func (s SysextDef) ExportPipelineNames() []string {
	return []string{image.SysextPipelineName(s.Name, s.Format)}
}

// Sysexts returns the resolved sysext definitions for this image type.
func (imgType *ImageTypeYAML) Sysexts(id distro.ID, archName string) []SysextDef {
	names := make([]string, 0, len(imgType.Extras.Sysexts))
	for name := range imgType.Extras.Sysexts {
		names = append(names, name)
	}
	slices.Sort(names)

	var res []SysextDef
	for _, name := range names {
		sysext := imgType.Extras.Sysexts[name]
		var pkgSet rpmmd.PackageSet
		for _, repo := range sysext.PackageConf.Repositories {
			pkgSet.Repositories = append(pkgSet.Repositories, repo.RepoConfig())
		}
		for _, ps := range sysext.PackageSets {
			pkgSet = pkgSet.Append(rpmmd.PackageSet{
				Include: ps.Include,
				Exclude: ps.Exclude,
			})
			for _, cond := range ps.Conditions {
				if cond.When.Eval(id, archName) {
					pkgSet = pkgSet.Append(rpmmd.PackageSet{
						Include: cond.Append.Include,
						Exclude: cond.Append.Exclude,
					})
				}
			}
		}
		slices.Sort(pkgSet.Include)
		slices.Sort(pkgSet.Exclude)
		format := sysext.Format
		if format == "" {
			format = "erofs"
		}
		paths := sysext.Paths
		if len(paths) == 0 {
			paths = []string{"/usr", "/opt"}
		}
		res = append(res, SysextDef{
			Name:                   name,
			Format:                 format,
			Paths:                  paths,
			ExcludePaths:           sysext.ExcludePaths,
			Packages:               pkgSet,
			Standalone:             sysext.PackageConf.Standalone,
			ExtensionReleaseName:   sysext.ExtensionRelease.Name,
			ExtensionReleaseStrict: sysext.ExtensionRelease.Strict,
			IncludeImageMetadata:   sysext.ExtensionRelease.IncludeImageMetadata,
		})
	}
	return res
}

type PartitionDef struct {
	Name        string
	Mountpoint  string
	Filename    string
	Compression string
}

func (s PartitionDef) ExportPipelineNames() []string {
	return []string{image.PartitionPipelineName(s.Name, s.Compression)}
}

type FileDef struct {
	Name        string
	Path        string
	Filename    string
	Compression string
}

func (s FileDef) ExportPipelineNames() []string {
	return []string{image.FilePipelineName(s.Name, s.Compression)}
}

// Partitions returns the resolved partition definitions for this image type.
func (imgType *ImageTypeYAML) Partitions() []PartitionDef {
	names := make([]string, 0, len(imgType.Extras.Partitions))
	for name := range imgType.Extras.Partitions {
		names = append(names, name)
	}
	slices.Sort(names)

	var res []PartitionDef
	for _, name := range names {
		sp := imgType.Extras.Partitions[name]
		res = append(res, PartitionDef{
			Name:        name,
			Mountpoint:  sp.Mountpoint,
			Filename:    sp.Filename,
			Compression: sp.Compression,
		})
	}
	return res
}

// Files returns the resolved file definitions for this image type.
// The path field supports Go templates with {{.Arch}} and {{.Distro.*}}.
func (imgType *ImageTypeYAML) Files(id distro.ID, archName string) ([]FileDef, error) {
	names := make([]string, 0, len(imgType.Extras.Files))
	for name := range imgType.Extras.Files {
		names = append(names, name)
	}
	slices.Sort(names)

	var res []FileDef
	for _, name := range names {
		f := imgType.Extras.Files[name]
		path := f.Path
		if strings.Contains(path, "{{") {
			rendered, err := renderFilePathTemplate(path, id, archName)
			if err != nil {
				return nil, err
			}
			path = rendered
		}
		res = append(res, FileDef{
			Name:        name,
			Path:        path,
			Filename:    f.Filename,
			Compression: f.Compression,
		})
	}
	return res, nil
}

func renderFilePathTemplate(path string, id distro.ID, archName string) (string, error) {
	data := struct {
		Arch   string
		Distro distro.ID
	}{
		Arch:   archName,
		Distro: id,
	}
	tmpl, err := template.New("file-path").Option("missingkey=error").Parse(path)
	if err != nil {
		return "", fmt.Errorf("cannot parse template for file path %q: %w", path, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("cannot execute template for file path %q: %w", path, err)
	}
	return buf.String(), nil
}

// PartitionTable returns the partionTable for the given distro/imgType.
func (imgType *ImageTypeYAML) PartitionTable(id distro.ID, archName string) (*disk.PartitionTable, error) {
	if imgType.PartitionTables == nil {
		return nil, fmt.Errorf("%w: %q", ErrNoPartitionTableForImgType, imgType.name)
	}
	pt, ok := imgType.PartitionTables[archName]
	if !ok {
		return nil, fmt.Errorf("%w (%q): %q", ErrNoPartitionTableForArch, id, archName)
	}

	if imgType.PartitionTablesOverrides != nil {
		for _, cond := range imgType.PartitionTablesOverrides.Conditions {
			if cond.When.Eval(id, archName) {
				pt = cond.Override[archName]
			}
		}
	}

	return pt, nil
}

// ImageConfig returns the image type specific ImageConfig
func (imgType *ImageTypeYAML) ImageConfig(id distro.ID, archName string) *distro.ImageConfig {
	imgConfig := imgType.ImageConfigYAML.ImageConfig
	for _, cond := range imgType.ImageConfigYAML.Conditions {
		if cond.When.Eval(id, archName) {
			imgConfig = cond.ShallowMerge.InheritFrom(imgConfig)

		}
	}

	return imgConfig
}

func expandKernelOptions(config *distro.ImageConfig, id distro.ID, archName string) (*distro.ImageConfig, error) {
	if config == nil {
		return nil, nil
	}
	result := *config
	if config.KernelOptions != nil {
		result.KernelOptions = slices.Clone(config.KernelOptions)
	}
	data := struct {
		Arch   string
		Distro distro.ID
	}{archName, id}
	for i, option := range result.KernelOptions {
		if !strings.Contains(option, "{{") {
			continue
		}
		tmpl, err := template.New("kernel-option").Option("missingkey=error").Parse(option)
		if err != nil {
			return nil, fmt.Errorf("cannot parse template for kernel option %q: %w", option, err)
		}
		var buf bytes.Buffer
		if err := tmpl.Execute(&buf, data); err != nil {
			return nil, fmt.Errorf("cannot execute template for kernel option %q: %w", option, err)
		}
		result.KernelOptions[i] = buf.String()
	}
	return &result, nil
}

// InstallerConfig returns the InstallerConfig for the given imgType
// Note that on conditions the InstallerConfig is fully replaced, do
// any merging in YAML
func (imgType *ImageTypeYAML) InstallerConfig(id distro.ID, archName string) (*distro.InstallerConfig, error) {
	installerConfig := imgType.InstallerConfigYAML.InstallerConfig
	for _, cond := range imgType.InstallerConfigYAML.Conditions {
		if cond.When.Eval(id, archName) {
			installerConfig = cond.ShallowMerge.InheritFrom(installerConfig)
		}
	}

	// WithExpandTemplates creates a deep copy and expands templates to prevent
	// concurrent modification when multiple architectures share the same config
	return installerConfig.WithExpandTemplates(id, archName)
}

// ISOConfig returns the ISOConfig for the given imgType
// Note that on conditions the ISOConfig is fully replaced, do
// any merging in YAML
func (imgType *ImageTypeYAML) ISOConfig(id distro.ID, archName string) *distro.ISOConfig {
	isoConfig := imgType.ISOConfigYAML.ISOConfig
	for _, cond := range imgType.ISOConfigYAML.Conditions {
		if cond.When.Eval(id, archName) {
			isoConfig = cond.ShallowMerge.InheritFrom(isoConfig)
		}
	}

	return isoConfig
}

// DiskConfig returns the DiskConfig for the given imgType
// Note that on conditions the DiskConfig is fully replaced, do
// any merging in YAML
func (imgType *ImageTypeYAML) DiskConfig(id distro.ID, archName string) *distro.DiskConfig {
	diskConfig := imgType.DiskConfigYAML.DiskConfig
	for _, cond := range imgType.DiskConfigYAML.Conditions {
		if cond.When.Eval(id, archName) {
			diskConfig = cond.ShallowMerge.InheritFrom(diskConfig)
		}
	}

	return diskConfig
}

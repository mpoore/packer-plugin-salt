// Copyright (c) HashiCorp, Inc.
// SPDX-License-Identifier: MPL-2.0

//go:generate packer-sdc mapstructure-to-hcl2 -type Config
//go:generate packer-sdc struct-markdown

package salt

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/hcl/v2/hcldec"
	"github.com/hashicorp/packer-plugin-sdk/common"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
	"github.com/hashicorp/packer-plugin-sdk/template/config"
	"github.com/hashicorp/packer-plugin-sdk/template/interpolate"
	"github.com/mpoore/packer-plugin-salt/version"
)

var saltConfigMap = map[string]string{
	"configStateDir_linux":    "/tmp/packer-provisioner-salt",
	"configStateDir_windows":  "C:/Windows/Temp/packer-provisioner-salt",
	"configPillarDir_linux":   "/tmp/packer-provisioner-salt-pillar",
	"configPillarDir_windows": "C:/Windows/Temp/packer-provisioner-salt-pillar",
	"configEnvFormat_linux":   "%s='%s' ",
	"configEnvFormat_windows": "set \"%s=%s\" & ",
}

var saltCommandMap = map[string]string{
	"cmdCreateDir_linux":        "mkdir -p '%s'",
	"cmdCreateDir_windows":      "powershell.exe -NoProfile -ExecutionPolicy Bypass -Command \"New-Item -ItemType Directory -Path '%s' -Force | Out-Null\"",
	"cmdDeleteDir_linux":        "rm -rf '%s'",
	"cmdDeleteDir_windows":      "powershell.exe -NoProfile -ExecutionPolicy Bypass -Command \"Remove-Item -LiteralPath '%s' -Recurse -Force\"",
	"cmdExtractArchive_windows": "powershell.exe -NoProfile -ExecutionPolicy Bypass -Command \"$ErrorActionPreference = 'Stop'; Expand-Archive -LiteralPath '%s' -DestinationPath '%s' -Force; Remove-Item -LiteralPath '%s' -Force\"",
	"cmdSaltCall_linux":         "sudo %ssalt-call --local --log-level=%s --file-root=%s state.apply %s",
	"cmdSaltCall_windows":       "%ssalt-call --local --log-level=%s --file-root=%s state.apply %s",
	"cmdSaltCallPillar_linux":   "sudo %ssalt-call --local --log-level=%s --file-root=%s --pillar-root=%s state.apply %s",
	"cmdSaltCallPillar_windows": "%ssalt-call --local --log-level=%s --file-root=%s --pillar-root=%s state.apply %s",
	"cmdSaltVer_linux":          "sudo salt-call --version",
	"cmdSaltVer_windows":        "salt-call --version",
}

type Config struct {
	// Embedded Packer fields (e.g. Communicator, PauseBefore, etc.)
	common.PackerConfig `mapstructure:",squash"`
	// Internal interpolation context, not user-configurable.
	ctx interpolate.Context

	// The target OS that the workload is using. This value determines the paths, environment
	// variable format and shell commands used on the guest. Supported values are:
	//
	// `linux` - This denotes that the target runs a Linux or Unix operating system.
	// `windows` - This denotes that the target runs a Windows operating system.
	//
	// If not specified, the provisioner detects the guest OS: a `winrm` connection is treated
	// as Windows, and otherwise the guest is probed using PowerShell and `uname`. Setting this
	// option skips detection entirely, which is useful if detection fails or is slow.
	OSType string `mapstructure:"os_type"`

	// The individual state files to be applied by Salt. These files must exist on
	// your local system where Packer is executing. State files are applied in the order
	// in which they appear in the parameter. This option is exclusive
	// with `state_tree`.
	StateFiles []string `mapstructure:"state_files"`

	// A path to the complete Salt state tree on your local system to be copied to the remote machine as the
	// `state_directory`. The structure of the state tree is flexible, however the use of this option assumes
	// that a `top.sls` file is present at the top of the state tree. The plugin assumes that Salt will evaluate
	// the `top.sls` file and match expressions to determine which individual states should be applied. This action
	// is referred to as a "highstate". This option is exclusive with `state_files`.
	//
	// For more details about states and highstates, refer to the [Salt documentation](https://docs.saltproject.io/en/latest/topics/tutorials/starting_states.html).
	StateTree string `mapstructure:"state_tree"`

	// The directory where state files will be uploaded to on the target system. Packer requires write
	// permissions in this directory. Default values are used if this option is not set.
	// The default value used will depend on the value of `os_type`. The default for Linux systems is:
	//
	// ```
	// /tmp/packer-provisioner-salt
	// ```
	//
	// For Windows systems the default is:
	//
	// ```
	// C:/Windows/Temp/packer-provisioner-salt
	// ```
	//
	// Windows paths are recommended to be set using `/` as the delimiter owing to more conventional
	// characters causing issues when this plugin is executed on a Linux system.
	StateDir string `mapstructure:"state_directory"`

	// The individual pillar files to be used by Salt. These files must exist on
	// the local system where Packer is executing. Individual pillar files must be referenced
	// directly by state files unless a 'top.sls' file is included. This option is exclusive
	// with `pillar_tree`.
	PillarFiles []string `mapstructure:"pillar_files"`

	// A path to the complete Salt pillar tree on your local system to be copied to the remote machine as the
	// `pillar_directory`. The structure of the pillar tree is flexible, however the use of this option assumes
	// that a `top.sls` file is present at the top of the pillar tree. The plugin assumes that Salt will evaluate
	// the `top.sls` file and match expressions to determine which individual pillars should be applied.
	// This option is exclusive with `pillar_files`.
	//
	// For more details about pillars, refer to the [Salt documentation](https://docs.saltproject.io/salt/user-guide/en/latest/topics/pillar.html).
	PillarTree string `mapstructure:"pillar_tree"`

	// The directory where pillar files will be uploaded to on the target system. Packer requires write
	// permissions in this directory. Default values are used if this option is not set.
	// The default value used will depend on the value of `os_type`. The default for Linux systems is:
	//
	// ```
	// /tmp/packer-provisioner-salt-pillar
	// ```
	//
	// For Windows systems the default is:
	//
	// ```
	// C:/Windows/Temp/packer-provisioner-salt-pillar
	// ```
	//
	// Windows paths are recommended to be set using `/` as the delimiter owing to more conventional
	// characters causing issues when this plugin is executed on a Linux system.
	PillarDir string `mapstructure:"pillar_directory"`

	// If set to `true`, the contents uploaded to the target system will be removed after
	// applying Salt states. By default this is set to `false`.
	Clean bool `mapstructure:"clean"`

	// A collection of environment variables that will be made available to the Salt process
	// when it is executed. The intended purpose of this facility is to enable secrets or
	// environment-specific information to be consumed when applying Salt states.
	//
	// For example:
	//
	// ```hcl
	// environment_vars = [ "SECRET_VALUE=${ var.build_secret }",
	//                      "CONFIG_VALUE=${ var.config_value }" ]
	// ```
	// This would expose the environment variables `SECRET_VALUE` and `CONFIG_VALUE` to the Salt process.
	// These environment variables can then be consumed within Salt states, for example:
	//
	// ```text
	// {% set secret_value = salt['environ.get']('SECRET_VALUE', 'default_value') %}
	// {% set config_value = salt['environ.get']('CONFIG_VALUE', 'default_value') %}
	// # Echo config value
	// echo config value:
	// cmd.run:
	//  - name: echo {{ config_value }}
	// ```
	EnvVars []string `mapstructure:"environment_vars"`

	// The log level used by salt-call for console messages.
	// The default for salt-call is 'warning', however this plugin uses the default of 'error'.
	// Possible valid values for salt-call are: all, garbage, trace, debug, info, warning, error, quiet.
	LogLevel string `mapstructure:"log_level"`
}

type Provisioner struct {
	config           Config
	stateFiles       []string
	pillarFiles      []string
	generatedData    map[string]interface{}
	userSetStateDir  bool
	userSetPillarDir bool
	userSetOSType    bool
	// probeTimeout bounds each guest OS / Salt version probe. Zero means
	// defaultProbeTimeout; tests override it to keep timeouts fast.
	probeTimeout time.Duration
}

// defaultProbeTimeout is generous on purpose: the first PowerShell launch on a
// freshly installed Windows guest can take well over 10 seconds while .NET
// compiles native images and Defender scans the assemblies it loads. A slow
// probe costs a little time once; a timed-out probe fails the whole build.
const defaultProbeTimeout = 60 * time.Second

// Connection types that can only reach a Windows guest. "ssh" is deliberately
// absent: Windows Server 2019 and later ship OpenSSH, so it proves nothing.
var windowsConnTypes = map[string]bool{
	"winrm":                  true,
	"dockerWindowsContainer": true,
}

// ----------------------------------------------------------------------------
// Configure and prepare
// ----------------------------------------------------------------------------
func (p *Provisioner) ConfigSpec() hcldec.ObjectSpec {
	return p.config.FlatMapstructure().HCL2Spec()
}

func (p *Provisioner) Prepare(raws ...interface{}) error {
	err := config.Decode(&p.config, &config.DecodeOpts{
		PluginType:         "salt",
		Interpolate:        true,
		InterpolateContext: &p.config.ctx,
	}, raws...)
	if err != nil {
		return err
	}

	var errs *packersdk.MultiError

	// Set default values
	// A user-supplied os_type overrides detection in Provision(). When it's
	// absent, "linux" is only a placeholder for the defaults computed below,
	// which are recalculated once the real OS is known.
	if p.config.OSType == "" {
		p.config.OSType = "linux"
	} else {
		p.config.OSType = strings.ToLower(p.config.OSType)
		p.userSetOSType = true
		if p.config.OSType != "linux" && p.config.OSType != "windows" {
			errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("permitted value for os_type is one of: linux, windows"))
		}
	}
	if p.config.EnvVars == nil {
		p.config.EnvVars = []string{}
	}
	if p.config.StateFiles == nil {
		p.config.StateFiles = []string{}
	}
	if p.config.PillarFiles == nil {
		p.config.PillarFiles = []string{}
	}
	if p.config.StateDir == "" {
		p.config.StateDir = p.getConfig("configStateDir")
	} else {
		p.userSetStateDir = true
	}
	if p.config.PillarDir == "" {
		p.config.PillarDir = p.getConfig("configPillarDir")
	} else {
		p.userSetPillarDir = true
	}

	// Validate exclusive options
	if len(p.config.StateFiles) != 0 && p.config.StateTree != "" {
		errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("either state_files or state_tree can be specified, not both"))
	}
	if len(p.config.StateFiles) == 0 && p.config.StateTree == "" {
		errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("either state_files or state_tree must be specified"))
	}
	if len(p.config.PillarFiles) != 0 && p.config.PillarTree != "" {
		errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("either pillar_files or pillar_tree can be specified, not both"))
	}

	// Validate any supplied environment variables
	for _, kv := range p.config.EnvVars {
		vs := strings.SplitN(kv, "=", 2)
		if len(vs) != 2 || vs[0] == "" {
			errs = packersdk.MultiErrorAppend(errs,
				fmt.Errorf("environment variable not in format 'key=value': %s", kv))
		}
	}

	// Validate supplied arrays of files
	for _, f := range p.config.StateFiles {
		if err := validateFileConfig(f, "state_files"); err != nil {
			errs = packersdk.MultiErrorAppend(errs, err)
		} else {
			p.stateFiles = append(p.stateFiles, f)
		}
	}
	for _, f := range p.config.PillarFiles {
		if err := validateFileConfig(f, "pillar_files"); err != nil {
			errs = packersdk.MultiErrorAppend(errs, err)
		} else {
			p.pillarFiles = append(p.pillarFiles, f)
		}
	}

	// Vaildate supplied file trees
	if p.config.StateTree != "" {
		if err := validateDirConfig(p.config.StateTree, "state_tree"); err != nil {
			errs = packersdk.MultiErrorAppend(errs, err)
		}
	}
	if p.config.PillarTree != "" {
		if err := validateDirConfig(p.config.PillarTree, "pillar_tree"); err != nil {
			errs = packersdk.MultiErrorAppend(errs, err)
		}
	}

	// Validate log level
	allowedValues := map[string]bool{
		"all":     true,
		"garbage": true,
		"trace":   true,
		"debug":   true,
		"info":    true,
		"warning": true,
		"error":   true,
		"quiet":   true,
	}

	if p.config.LogLevel != "" {
		if !allowedValues[p.config.LogLevel] {
			errs = packersdk.MultiErrorAppend(errs, fmt.Errorf("permitted value for log_level is one of: all, garbage, trace, debug, info, warning, error, quiet"))
		}
	} else {
		p.config.LogLevel = "error"
	}

	if errs != nil && len(errs.Errors) > 0 {
		return errs
	}

	return nil
}

// ----------------------------------------------------------------------------
// Provision method
// ----------------------------------------------------------------------------
func (p *Provisioner) Provision(ctx context.Context, ui packersdk.Ui, comm packersdk.Communicator, generatedData map[string]interface{}) error {
	p.generatedData = generatedData
	ui.Say(fmt.Sprintf("============================================"))
	ui.Say(fmt.Sprintf("Salt provisioner plugin version: %s", version.PluginVersion))

	// Determine guest OS, unless the user told us
	if p.userSetOSType {
		ui.Say(fmt.Sprintf("Salt provisioner guest OS type:  %s (from os_type)", p.config.OSType))
	} else {
		detectedOS, err := p.detectGuestOS(comm, ui)
		if err != nil {
			return err
		}
		p.config.OSType = detectedOS
	}

	// Detect Salt version
	var saltVer string = p.detectSaltVersion(comm, ui)
	ui.Say(fmt.Sprintf("Salt version installed on guest: %s", saltVer))
	ui.Say("Provisioning with Salt...")

	// Re-apply OS-dependent defaults now that the real OS is known.
	// These were set during Prepare() using the linux fallback; if the user
	// didn't explicitly configure them, recalculate for the detected OS.
	if !p.userSetStateDir {
		p.config.StateDir = p.getConfig("configStateDir")
	}
	if !p.userSetPillarDir {
		p.config.PillarDir = p.getConfig("configPillarDir")
	}

	// Upload state tree or create directory for state files
	if p.config.StateTree != "" {
		ui.Say("Uploading State Tree...")
		if err := p.uploadDir(ui, comm, p.config.StateDir, p.config.StateTree); err != nil {
			return fmt.Errorf("error uploading state_tree: %s", err)
		}
	} else {
		ui.Say("Creating Salt state directory...")
		if err := p.createDir(ui, comm, p.config.StateDir); err != nil {
			return fmt.Errorf("error creating state directory: %s", err)
		}
	}

	// Upload pillar tree
	if p.config.PillarTree != "" {
		ui.Say("Uploading Pillar Tree...")
		if err := p.uploadDir(ui, comm, p.config.PillarDir, p.config.PillarTree); err != nil {
			return fmt.Errorf("error uploading pillar_tree: %s", err)
		}
	}

	// Create directory for pillar files
	if len(p.pillarFiles) > 0 {
		ui.Say("Creating Salt pillar directory...")
		if err := p.createDir(ui, comm, p.config.PillarDir); err != nil {
			return fmt.Errorf("error creating pillar directory: %s", err)
		}
	}

	// Upload state files
	if len(p.stateFiles) > 0 {
		if err := p.uploadFiles(ui, comm, p.stateFiles, p.config.StateDir); err != nil {
			return err
		}
	}

	// Upload pillar files
	if len(p.pillarFiles) > 0 {
		if err := p.uploadFiles(ui, comm, p.pillarFiles, p.config.PillarDir); err != nil {
			return err
		}
	}

	if err := p.executeSalt(ui, comm); err != nil {
		return fmt.Errorf("error executing Salt: %s", err)
	}

	if p.config.Clean {
		ui.Say("Cleaning up state and pillar directories...")
		_ = p.removeDir(ui, comm, p.config.StateDir)
		_ = p.removeDir(ui, comm, p.config.PillarDir)
	}
	ui.Say(fmt.Sprintf("============================================"))
	return nil
}

// ----------------------------------------------------------------------------
// File and directory helper methods
// ----------------------------------------------------------------------------
func (p *Provisioner) uploadFiles(ui packersdk.Ui, comm packersdk.Communicator, sourceFiles []string, targetDir string) error {
	for _, f := range sourceFiles {
		if err := p.uploadSingleFile(ui, comm, f, targetDir); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provisioner) uploadSingleFile(ui packersdk.Ui, comm packersdk.Communicator, uploadFile string, uploadDir string) error {
	localFile, _ := filepath.Abs(uploadFile)
	ui.Say(fmt.Sprintf("Uploading file %s to %s", localFile, uploadDir))

	remoteDir := filepath.ToSlash(filepath.Join(uploadDir, filepath.Dir(uploadFile)))
	remoteFile := filepath.ToSlash(filepath.Join(uploadDir, uploadFile))

	if err := p.createDir(ui, comm, remoteDir); err != nil {
		return err
	}

	if err := p.uploadFile(ui, comm, remoteFile, localFile); err != nil {
		return err
	}
	return nil
}

func (p *Provisioner) uploadDir(ui packersdk.Ui, comm packersdk.Communicator, dst, src string) error {
	if p.config.OSType == "windows" {
		return p.uploadDirAsArchive(ui, comm, dst, src)
	}
	if err := p.createDir(ui, comm, dst); err != nil {
		return err
	}
	if src[len(src)-1] != '/' {
		src += "/"
	}
	ui.Say(fmt.Sprintf("Uploading local directory %s to remote directory %s", src, dst))
	return comm.UploadDir(dst, src, nil)
}

// uploadDirAsArchive zips a local directory, uploads it as a single file and
// expands it on the guest. Over WinRM every file is otherwise transferred as
// many small base64 chunks, which is slow and leaves a large window for a
// dropped connection to lose or truncate individual files.
func (p *Provisioner) uploadDirAsArchive(ui packersdk.Ui, comm packersdk.Communicator, dst, src string) error {
	archive, err := os.CreateTemp("", "packer-provisioner-salt-*.zip")
	if err != nil {
		return fmt.Errorf("error creating local archive: %s", err)
	}
	defer os.Remove(archive.Name())
	defer archive.Close()

	count, err := zipDir(src, archive)
	if err != nil {
		return fmt.Errorf("error archiving %s: %s", src, err)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("error reading local archive: %s", err)
	}
	info, err := archive.Stat()
	if err != nil {
		return fmt.Errorf("error reading local archive: %s", err)
	}

	remoteArchive := strings.TrimRight(dst, "/\\") + ".zip"
	ui.Say(fmt.Sprintf("Uploading local directory %s to remote directory %s as an archive (%d files, %d bytes)", src, dst, count, info.Size()))
	if err := comm.Upload(remoteArchive, archive, nil); err != nil {
		return fmt.Errorf("error uploading archive %s: %s", remoteArchive, err)
	}

	quoted := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	command := fmt.Sprintf(p.getCommand("cmdExtractArchive"), quoted(remoteArchive), quoted(dst), quoted(remoteArchive))
	ui.Say(fmt.Sprintf("Expanding archive %s to %s", remoteArchive, dst))
	cmd := &packersdk.RemoteCmd{Command: command}
	if err := cmd.RunWithUi(context.TODO(), comm, ui); err != nil {
		return err
	}
	if cmd.ExitStatus() != 0 {
		return fmt.Errorf("non-zero exit status %d while expanding archive %s", cmd.ExitStatus(), remoteArchive)
	}
	return nil
}

// zipDir writes every file below src to w as a zip archive, using paths
// relative to src, and returns the number of files written. Symlinks to files
// are followed; symlinks to directories are not.
func zipDir(src string, w io.Writer) (int, error) {
	zw := zip.NewWriter(w)
	count := 0
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if info, err = os.Stat(path); err != nil {
				return err
			}
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		header.Method = zip.Deflate
		f, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		if _, err := io.Copy(f, in); err != nil {
			return err
		}
		count++
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, zw.Close()
}

func (p *Provisioner) createDir(ui packersdk.Ui, comm packersdk.Communicator, dir string) error {
	cmd := &packersdk.RemoteCmd{Command: fmt.Sprintf(p.getCommand("cmdCreateDir"), dir)}
	ui.Say(fmt.Sprintf("Creating directory: %s", dir))
	if err := cmd.RunWithUi(context.TODO(), comm, ui); err != nil {
		return err
	}
	if cmd.ExitStatus() != 0 {
		return fmt.Errorf("non-zero exit status while creating directory")
	}
	return nil
}

func (p *Provisioner) removeDir(ui packersdk.Ui, comm packersdk.Communicator, dir string) error {
	cmd := &packersdk.RemoteCmd{Command: fmt.Sprintf(p.getCommand("cmdDeleteDir"), dir)}
	ui.Say(fmt.Sprintf("Removing directory: %s", dir))
	_ = cmd.RunWithUi(context.TODO(), comm, ui)
	return nil
}

func (p *Provisioner) uploadFile(ui packersdk.Ui, comm packersdk.Communicator, dst, src string) error {
	f, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("error opening file %s: %s", src, err)
	}
	defer f.Close()
	ui.Say(fmt.Sprintf("Uploading file: %s", src))
	return comm.Upload(dst, f, nil)
}

func validateDirConfig(path string, cfg string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: %s invalid: %s", cfg, path, err)
	} else if !info.IsDir() {
		return fmt.Errorf("%s: %s must be a directory", cfg, path)
	}
	return nil
}

func validateFileConfig(path string, cfg string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: %s invalid: %s", cfg, path, err)
	} else if info.IsDir() {
		return fmt.Errorf("%s: %s must be a file", cfg, path)
	}
	return nil
}

// ----------------------------------------------------------------------------
// Salt execution methods
// ----------------------------------------------------------------------------
func (p *Provisioner) executeSalt(ui packersdk.Ui, comm packersdk.Communicator) error {
	// Prepare environment variables
	envVars := p.createFlattenedEnvVars()

	// Execute Salt
	if len(p.config.StateFiles) != 0 {
		for _, stateFile := range p.stateFiles {
			if err := p.executeSaltState(ui, comm, envVars, stateFile); err != nil {
				return err
			}
		}
	} else {
		if err := p.executeSaltState(ui, comm, envVars, ""); err != nil {
			return err
		}
	}

	return nil
}

func (p *Provisioner) executeSaltState(ui packersdk.Ui, comm packersdk.Communicator, envVars string, stateFile string) error {
	ctx := context.TODO()
	stateName := strings.ReplaceAll(stateFile, ".sls", "")

	var rawCommand string
	if len(p.config.PillarTree) > 0 {
		rawCommand = p.getCommand("cmdSaltCallPillar")
	} else {
		rawCommand = p.getCommand("cmdSaltCall")
	}

	// Select args based on whether PillarTree is present
	var args []any
	if len(p.config.PillarTree) > 0 {
		args = []any{envVars, p.config.LogLevel, p.config.StateDir, p.config.PillarDir, stateName}
	} else {
		args = []any{envVars, p.config.LogLevel, p.config.StateDir, stateName}
	}

	command := fmt.Sprintf(rawCommand, args...)

	ui.Say(fmt.Sprintf("Executing Salt: %s", command))
	cmd := &packersdk.RemoteCmd{Command: command}

	if err := cmd.RunWithUi(ctx, comm, ui); err != nil {
		return err
	}
	if cmd.ExitStatus() != 0 {
		if cmd.ExitStatus() == 127 {
			return fmt.Errorf("%s could not be found, verify that it is available on the path after connecting to the machine", command)
		}
		return fmt.Errorf("non-zero exit status: %d", cmd.ExitStatus())
	}

	return nil
}

// ----------------------------------------------------------------------------
// Salt execution / configuration helper methods
// ----------------------------------------------------------------------------
func (p *Provisioner) getCommand(valueName string) string {

	valueName = valueName + "_" + p.config.OSType
	return saltCommandMap[valueName]
}

func (p *Provisioner) getConfig(valueName string) string {

	valueName = valueName + "_" + p.config.OSType
	return saltConfigMap[valueName]
}

func (p *Provisioner) createFlattenedEnvVars() string {
	keys, envVars := p.escapeEnvVars()

	// Re-assemble vars into the guest OS's format and flatten
	format := p.getConfig("configEnvFormat")
	var flattened string
	for _, key := range keys {
		flattened += fmt.Sprintf(format, key, envVars[key])
	}

	return flattened
}

func (p *Provisioner) escapeEnvVars() ([]string, map[string]string) {
	envVars := make(map[string]string)

	// Split vars into key/value components
	for _, envVar := range p.config.EnvVars {
		keyValue := strings.SplitN(envVar, "=", 2)
		// Store pair, replacing any single quotes in value so they parse
		// correctly with required environment variable format
		envVars[keyValue[0]] = strings.Replace(keyValue[1], "'", `'"'"'`, -1)
	}

	// Create a list of env var keys in sorted order
	var keys []string
	for k := range envVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	return keys, envVars
}

// ----------------------------------------------------------------------------
// Guest OS helper methods
// ----------------------------------------------------------------------------
// runGuestProbe runs a remote command with a timeout and returns its trimmed
// stdout. A non-nil error means the probe gave no usable signal; it says why
// (couldn't start, non-zero exit, or timed out) so failures can be diagnosed.
func (p *Provisioner) runGuestProbe(comm packersdk.Communicator, command string) (string, error) {
	timeout := p.probeTimeout
	if timeout == 0 {
		timeout = defaultProbeTimeout
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := &packersdk.RemoteCmd{Command: command}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := comm.Start(ctx, cmd); err != nil {
		return "", fmt.Errorf("could not be started: %w", err)
	}

	done := make(chan int, 1)
	go func() {
		done <- cmd.Wait() // returns the exit status, not an error
	}()

	select {
	case exitStatus := <-done:
		if exitStatus != 0 {
			msg := fmt.Sprintf("exited with status %d", exitStatus)
			if detail := firstLine(stderr.String()); detail != "" {
				msg += ": " + detail
			}
			return "", fmt.Errorf("%s", msg)
		}
	case <-time.After(timeout):
		return "", fmt.Errorf("timed out after %s", timeout)
	}

	return strings.TrimSpace(stdout.String()), nil
}

// firstLine returns the first non-blank line of s, trimmed and truncated, for
// use in short diagnostic messages.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if len(line) > 200 {
				line = line[:200] + "..."
			}
			return line
		}
	}
	return ""
}

const (
	probeWindowsCmd = "powershell -NoProfile -NonInteractive -Command [System.Environment]::OSVersion.Platform"
	probeLinuxCmd   = "uname -s"
)

// detectGuestOS first checks whether the connection type can only mean
// Windows, then positively probes for both Windows and Linux rather than
// assuming Linux whenever the Windows probe fails - a failed/timed-out probe
// is not evidence of anything, so guessing wrong here would silently corrupt
// paths, env var format, and shell syntax for the rest of the run.
func (p *Provisioner) detectGuestOS(comm packersdk.Communicator, ui packersdk.Ui) (string, error) {
	// Not every builder populates ConnType, so treat it as a hint only.
	if connType, ok := p.generatedData["ConnType"].(string); ok && windowsConnTypes[connType] {
		ui.Say(fmt.Sprintf("Salt provisioner guest OS type:  windows (from %s communicator)", connType))
		return "windows", nil
	}

	winResult, winErr := p.runGuestProbe(comm, probeWindowsCmd)
	if winErr == nil {
		if winResult == "Win32NT" {
			ui.Say("Salt provisioner guest OS type:  windows")
			return "windows", nil
		}
		winErr = fmt.Errorf("returned unexpected output %q", firstLine(winResult))
	}

	linResult, linErr := p.runGuestProbe(comm, probeLinuxCmd)
	if linErr == nil {
		if strings.EqualFold(linResult, "Linux") {
			ui.Say("Salt provisioner guest OS type:  linux")
			return "linux", nil
		}
		linErr = fmt.Errorf("returned unexpected output %q", firstLine(linResult))
	}

	return "", fmt.Errorf("could not reliably detect guest OS type; set os_type explicitly "+
		"(Windows probe %v; Linux probe %v)", winErr, linErr)
}

// detectSaltVersion returns the installed Salt version and codename, e.g.
// "3006.23 (Sulfur)", parsed from `salt-call --version` output of the form
// "salt-call 3006.23 (Sulfur)". Failure here is non-fatal - it's used for
// informational logging only, so we fall back to "unknown" and carry on.
func (p *Provisioner) detectSaltVersion(comm packersdk.Communicator, ui packersdk.Ui) string {
	command := p.getCommand("cmdSaltVer")

	result, err := p.runGuestProbe(comm, command)
	if err != nil {
		ui.Say("Could not detect the installed Salt version, continuing anyway")
		return "unknown"
	}

	// Drop the leading "salt-call" token, keep "<version> (<codename>)"
	fields := strings.Fields(result)
	if len(fields) < 2 {
		ui.Say("Could not parse the installed Salt version, continuing anyway")
		return "unknown"
	}

	return strings.Join(fields[1:], " ")
}